package sync_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	gosync "sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/exportdb"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/db/projectdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/kiro"
	"go.kenn.io/agentsview/internal/parser/opencode"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/sourcefile"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/agentsview/internal/testutil"
	"go.kenn.io/docbank/document/ocr"
)

func WithClaudeDirs(dirs []string) syncenv.Option {
	return func(o *syncenv.TestEnvOpts) {
		o.ClaudeDirs = dirs
	}
}

func WithCodexDirs(dirs []string) syncenv.Option {
	return func(o *syncenv.TestEnvOpts) {
		o.CodexDirs = dirs
	}
}

func WithCursorDirs(dirs []string) syncenv.Option {
	return func(o *syncenv.TestEnvOpts) {
		o.CursorDirs = dirs
	}
}

func WithOpenCodeDirs(dirs []string) syncenv.Option {
	return func(o *syncenv.TestEnvOpts) {
		o.OpencodeDirs = dirs
	}
}

func WithEmitter(em sync.Emitter) syncenv.Option {
	return func(o *syncenv.TestEnvOpts) {
		o.Emitter = em
	}
}

func TestGrokSummaryCountsSurviveSync(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	summaryPath := filepath.Join(
		root,
		"cwd-key",
		"sess-1",
		"summary.json",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(summaryPath), 0o755))
	require.NoError(t, os.WriteFile(summaryPath, []byte(`{
		"summary":"Preserve Grok counts",
		"firstPrompt":"resume the build",
		"modelId":"grok-code-fast",
		"createdAt":"2026-07-08T10:00:00Z",
		"updatedAt":"2026-07-08T10:30:00Z",
		"lastActiveAt":"2026-07-08T10:31:00Z",
		"numMessages":6,
		"worktreeLabel":"agentsview"
	}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(
		root, "cwd-key", "sess-1", "signals.json",
	), []byte(`{
		"tokenUsage": {
			"peakContextTokens": 4096
		}
	}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(
		root, "cwd-key", "sess-1", "updates.jsonl",
	), []byte(`{"params":{"update":{"usage":{"inputTokens":131966,"outputTokens":326,"totalTokens":132292,"cachedReadTokens":131456,"reasoningTokens":122,"modelCalls":1,"apiDurationMs":7493,"costUsdTicks":424128000,"modelUsage":{"grok-4.5-build":{"inputTokens":131966,"outputTokens":326,"totalTokens":132292,"cachedReadTokens":131456,"reasoningTokens":122,"modelCalls":1,"apiDurationMs":7493,"costUsdTicks":424128000}},"numTurns":1}}}}`+"\n"), 0o644))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentGrok: {root},
		},
		Machine: "local",
	})

	stats := engine.SyncAll(t.Context(), nil)
	require.GreaterOrEqual(t, stats.Synced, 1)

	sess, err := database.GetSession(t.Context(), "grok:sess-1")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 6, sess.MessageCount)
	assert.Equal(t, 1, sess.UserMessageCount)
	assert.True(t, sess.HasPeakContextTokens)
	assert.Equal(t, 4096, sess.PeakContextTokens)

	promptSearch, err := database.Search(t.Context(), db.SearchFilter{
		Query: "resume the build",
		Limit: 5,
	})
	require.NoError(t, err)
	require.Len(t, promptSearch.Results, 1)
	assert.Equal(t, "grok:sess-1", promptSearch.Results[0].SessionID)

	nameSearch, err := database.Search(t.Context(), db.SearchFilter{
		Query: "Preserve Grok counts",
		Limit: 5,
	})
	require.NoError(t, err)
	require.Len(t, nameSearch.Results, 1)
	assert.Equal(t, "grok:sess-1", nameSearch.Results[0].SessionID)

	daily, err := database.GetDailyUsage(t.Context(), usagedb.UsageFilter{
		From: "2026-07-08", To: "2026-07-08", Agent: "grok",
	})
	require.NoError(t, err)
	assert.Equal(t, 510, daily.Totals.InputTokens)
	assert.Equal(t, 131456, daily.Totals.CacheReadTokens)
	assert.Equal(t, 326, daily.Totals.OutputTokens)
	assert.Equal(t, money.Money{Microdollars: 42_413}, daily.Totals.TotalCost)

	usage, err := database.GetSessionUsage(
		t.Context(), "grok:sess-1", true,
	)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Contains(t, usage.Models, "grok-4.5-build")
	assert.True(t, usage.HasCost)
	assert.Equal(t, money.Money{Microdollars: 42_413}, usage.Cost)
	require.Len(t, usage.Breakdown, 1)
	assert.Equal(t, 510, usage.Breakdown[0].InputTokens)
	assert.Equal(t, 131456, usage.Breakdown[0].CacheReadInputTokens)
	assert.Equal(t, 326, usage.Breakdown[0].OutputTokens)
	assert.True(t, usage.Breakdown[0].HasCost)
	assert.Equal(t, money.Money{Microdollars: 42_413}, usage.Breakdown[0].Cost)

	events, err := database.GetUsageEvents(
		t.Context(), "grok:sess-1",
	)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, 122, events[0].ReasoningTokens)
	require.NotNil(t, events[0].Cost)
	assert.Equal(t, money.Money{Microdollars: 42_413}, *events[0].Cost)

	exported, err := database.ExportSessionSummaries(
		t.Context(),
		exportdb.SessionExportOptions{
			Filter: db.SessionFilter{Agent: "grok"},
			Limit:  10,
			Format: "json",
		},
	)
	require.NoError(t, err)
	require.Len(t, exported.Rows, 1)
	require.NotNil(t, exported.Rows[0].ModelUsage)
	assert.Equal(t, 122, exported.Rows[0].ModelUsage.ReasoningTokens)
	require.Contains(t, exported.Rows[0].ModelUsage.ByModel, "grok-4.5-build")
	assert.Equal(t, 122,
		exported.Rows[0].ModelUsage.ByModel["grok-4.5-build"].ReasoningTokens,
	)
}

func TestGrokToolCompletionContributesToActivity(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	sessionDir := filepath.Join(root, "workspace-key", "session-tool-completion")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionDir, "summary.json"),
		[]byte(`{
			"info":{"id":"session-tool-completion","cwd":"/workspace/sample-project"},
			"session_summary":"tool completion timing",
			"created_at":"2023-11-14T22:13:20Z",
			"updated_at":"2023-11-14T22:14:30Z"
		}`),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionDir, "chat_history.jsonl"),
		[]byte(strings.Join([]string{
			`{"type":"user","content":"inspect the sample"}`,
			`{"type":"assistant","content":"","tool_calls":[{"id":"call-sample","name":"read_file","arguments":"{\"target_file\":\"sample.txt\"}"}],"model_id":"grok-test"}`,
			`{"type":"tool_result","tool_call_id":"call-sample","content":"example contents"}`,
		}, "\n")+"\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionDir, "updates.jsonl"),
		[]byte(strings.Join([]string{
			`{"timestamp":1700000000,"method":"session/update","params":{"sessionId":"session-tool-completion","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"inspect the sample"}}}}`,
			`{"timestamp":1700000010,"method":"session/update","params":{"sessionId":"session-tool-completion","update":{"sessionUpdate":"tool_call","toolCallId":"call-sample","title":"read_file"}}}`,
			`{"timestamp":1700000070,"method":"session/update","params":{"sessionId":"session-tool-completion","update":{"sessionUpdate":"tool_call_update","toolCallId":"call-sample","status":"completed"}}}`,
		}, "\n")+"\n"),
		0o644,
	))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}},
		Machine:   "test-machine",
	})
	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)

	messages, err := database.GetMessages(
		t.Context(), "grok:session-tool-completion", 0, 100, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Len(t, messages[1].ToolCalls, 1)
	require.Len(t, messages[1].ToolCalls[0].ResultEvents, 2)
	assert.Equal(t, "started", messages[1].ToolCalls[0].ResultEvents[0].Status)
	assert.Equal(t, "2023-11-14T22:13:30Z", messages[1].ToolCalls[0].ResultEvents[0].Timestamp)
	assert.Equal(t, "completed", messages[1].ToolCalls[0].ResultEvents[1].Status)
	assert.Equal(t, "2023-11-14T22:14:30Z", messages[1].ToolCalls[0].ResultEvents[1].Timestamp)

	query, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2023-11-14", Timezone: "UTC",
	}, time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(
		t.Context(), db.AnalyticsFilter{Timezone: "UTC"}, query,
	)
	require.NoError(t, err)
	require.Len(t, report.BySession, 1)
	require.NotNil(t, report.BySession[0].AgentMinutes)
	assert.InDelta(t, 70.0/60.0, *report.BySession[0].AgentMinutes, 1e-9)
}

func TestGrokBackendToolCompletionContributesToActivity(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	sessionDir := filepath.Join(root, "workspace-key", "session-backend-tool")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionDir, "summary.json"),
		[]byte(`{
			"info":{"id":"session-backend-tool","cwd":"/workspace/sample-project"},
			"session_summary":"backend tool timing",
			"created_at":"2023-11-14T22:13:20Z",
			"updated_at":"2023-11-14T22:14:30Z"
		}`),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionDir, "chat_history.jsonl"),
		[]byte(strings.Join([]string{
			`{"type":"user","content":"search for an example"}`,
			`{"type":"backend_tool_call","kind":{"tool_type":"web_search","id":"search-sample","status":"completed","action":{"type":"search","query":"example query","sources":[]}}}`,
		}, "\n")+"\n"),
		0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(sessionDir, "updates.jsonl"),
		[]byte(strings.Join([]string{
			`{"timestamp":1700000000,"method":"session/update","params":{"sessionId":"session-backend-tool","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"search for an example"}}}}`,
			`{"timestamp":1700000010,"method":"session/update","params":{"sessionId":"session-backend-tool","update":{"sessionUpdate":"tool_call","toolCallId":"search-sample","title":"Web search:"}}}`,
			`{"timestamp":1700000070,"method":"session/update","params":{"sessionId":"session-backend-tool","update":{"sessionUpdate":"tool_call_update","toolCallId":"search-sample","status":"completed"}}}`,
		}, "\n")+"\n"),
		0o644,
	))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}},
		Machine:   "test-machine",
	})
	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)

	messages, err := database.GetMessages(
		t.Context(), "grok:session-backend-tool", 0, 100, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Len(t, messages[1].ToolCalls, 1)
	require.Len(t, messages[1].ToolCalls[0].ResultEvents, 2)
	assert.Equal(t, "started", messages[1].ToolCalls[0].ResultEvents[0].Status)
	assert.Equal(t, "completed", messages[1].ToolCalls[0].ResultEvents[1].Status)

	query, err := activity.ResolveQuery(activity.QueryInput{
		Preset: "day", Date: "2023-11-14", Timezone: "UTC",
	}, time.Date(2030, time.January, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(
		t.Context(), db.AnalyticsFilter{Timezone: "UTC"}, query,
	)
	require.NoError(t, err)
	require.Len(t, report.BySession, 1)
	require.NotNil(t, report.BySession[0].AgentMinutes)
	assert.InDelta(t, 70.0/60.0, *report.BySession[0].AgentMinutes, 1e-9)
}

type openCodeFamilySQLiteCase struct {
	name   string
	agent  parser.AgentType
	dbName string
	prefix string
}

func openCodeFamilySQLiteCases() []openCodeFamilySQLiteCase {
	return []openCodeFamilySQLiteCase{
		{
			name: "opencode", agent: parser.AgentOpenCode,
			dbName: "opencode.db", prefix: "opencode:",
		},
		{
			name: "kilo", agent: parser.AgentKilo,
			dbName: "kilo.db", prefix: "kilo:",
		},
		{
			name: "mimocode", agent: parser.AgentMiMoCode,
			dbName: "mimocode.db", prefix: "mimocode:",
		},
		{
			name: "icodemate", agent: parser.AgentIcodemate,
			dbName: "icodemate.db", prefix: "icodemate:",
		},
	}
}

func newOpenCodeFamilySQLiteTestEngine(
	t *testing.T,
	agent parser.AgentType,
	root string,
	database *archivedb.DB,
) *sync.Engine {
	t.Helper()
	return sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			agent: {root},
		},
		Machine: "local",
	})
}

func seedOpenCodeSQLiteTextSession(
	t *testing.T,
	oc *syncenv.OpenCodeTestDB,
	projectID, sessionID string,
	timeCreated, timeUpdated int64,
	userContent, assistantContent string,
) {
	t.Helper()
	oc.AddSession(t, sessionID, projectID, timeCreated, timeUpdated)
	userMessageID := sessionID + "-msg-user"
	assistantMessageID := sessionID + "-msg-assistant"
	oc.AddMessage(t, userMessageID, sessionID, "user", timeCreated)
	oc.AddMessage(
		t, assistantMessageID, sessionID, "assistant", timeCreated+1,
	)
	oc.AddTextPart(
		t, userMessageID+"-part", sessionID, userMessageID,
		userContent, timeCreated,
	)
	oc.AddTextPart(
		t, assistantMessageID+"-part", sessionID,
		assistantMessageID, assistantContent, timeCreated+1,
	)
}

func openCodeLocalModifiedSnapshot(
	t *testing.T,
	database *archivedb.DB,
	sessionIDs ...string,
) map[string]string {
	t.Helper()

	out := make(map[string]string, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		sess, err := database.GetSessionFull(t.Context(), sessionID)
		require.NoError(t, err, "GetSessionFull(%q)", sessionID)
		require.NotNil(t, sess, "session %q not found", sessionID)
		require.NotNil(t, sess.LocalModifiedAt,
			"local_modified_at for %q", sessionID)
		out[sessionID] = *sess.LocalModifiedAt
	}
	return out
}

func openCodeStoredSession(
	t *testing.T,
	database *archivedb.DB,
	sessionID string,
) *db.Session {
	t.Helper()
	sess, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err, "GetSessionFull(%q)", sessionID)
	require.NotNil(t, sess, "session %q not found", sessionID)
	return sess
}

func setFileMtime(t *testing.T, path string, mtimeNS int64) {
	t.Helper()
	ts := time.Unix(0, mtimeNS)
	require.NoError(t, os.Chtimes(path, ts, ts), "chtimes %s", path)
}

// TestSyncPathsContextCancelledAbortsWithoutWriting pins shutdown
// responsiveness for watcher-driven syncs: SyncPathsContext must honor its
// context and abort before writing, instead of running the sync to
// completion while Watcher.Stop (and therefore SIGTERM shutdown) waits on
// it. The same paths sync fine once the context is live again.
func TestSyncPathsContextCancelledAbortsWithoutWriting(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	const sessionID = "oc-cancelled-sync"
	sessionPath := storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/oc-app", "Cancelled Sync",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"cancelled sync reply", 1704067201000,
	)

	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	env.Engine.SyncPathsContext(cancelled, []string{sessionPath})

	sess, err := env.DB.GetSessionFull(
		t.Context(), "opencode:"+sessionID,
	)
	require.NoError(t, err, "GetSessionFull after cancelled sync")
	assert.Nil(t, sess,
		"a cancelled watcher sync must not write the session")

	env.Engine.SyncPathsContext(
		t.Context(), []string{sessionPath},
	)
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID, "cancelled sync reply",
	)
}

func TestSyncEngineOpenCodeFamilySQLiteDropsUnchangedContainerSessions(
	t *testing.T,
) {
	for _, tt := range openCodeFamilySQLiteCases() {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			database := dbtest.OpenTestDB(t)
			engine := newOpenCodeFamilySQLiteTestEngine(
				t, tt.agent, root, database,
			)
			oc := syncenv.CreateOpenCodeLikeDB(
				t, filepath.Join(root, tt.dbName), tt.name,
			)
			oc.AddProject(t, "proj", "/home/user/code/opencode-app")
			seedOpenCodeSQLiteTextSession(
				t, oc, "proj", "stable-one",
				1779012000000, 1779012030000,
				"first prompt", "first answer",
			)
			seedOpenCodeSQLiteTextSession(
				t, oc, "proj", "stable-two",
				1779012100000, 1779012130000,
				"second prompt", "second answer",
			)

			stats := engine.SyncAll(t.Context(), nil)
			require.False(t, stats.Aborted, "first sync aborted: %+v", stats)
			assert.Equal(t, 2, stats.Synced, "first sync writes both sessions")

			sessionIDs := []string{
				tt.prefix + "stable-one",
				tt.prefix + "stable-two",
			}
			before := openCodeLocalModifiedSnapshot(
				t, database, sessionIDs...,
			)

			scans := opencode.OpenCodeContainerChildScans()
			lookups := opencode.OpenCodeSessionChildLookups()
			stats = engine.SyncAll(t.Context(), nil)
			require.False(t, stats.Aborted, "second sync aborted: %+v", stats)
			assert.Equal(t, 0, stats.Synced,
				"unchanged %s SQLite container sessions must be dropped", tt.name)

			assert.Equal(t, 2, stats.Skipped)
			assert.Zero(t, opencode.OpenCodeContainerChildScans()-scans)
			assert.Zero(t, opencode.OpenCodeSessionChildLookups()-lookups)
			after := openCodeLocalModifiedSnapshot(
				t, database, sessionIDs...,
			)
			assert.Equal(t, before, after,
				"unchanged %s rows must not be rewritten", tt.name)
		})
	}
}

// TestSyncEngineOpenCodeSQLiteWALOnlyChangeStillReemits pins the gate's WAL
// awareness: OpenCode runs its database in WAL mode, where a committed write
// only appends frames to opencode.db-wal and leaves the main file's size,
// mtime, and header change counter untouched until a checkpoint. A change
// that lands only in the WAL must still be re-parsed and re-emitted.
func TestSyncEngineOpenCodeSQLiteWALOnlyChangeStillReemits(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.MustExec(t, "enable WAL", "PRAGMA journal_mode=WAL")
	oc.AddProject(t, "proj", "/home/user/code/opencode-app")
	seedOpenCodeSQLiteTextSession(
		t, oc, "proj", "wal-session",
		1779012000000, 1779012030000,
		"original prompt", "original answer",
	)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "first sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced, "first sync writes the session")

	dbPath := filepath.Join(env.OpencodeDir, "opencode.db")
	before, err := os.Stat(dbPath)
	require.NoError(t, err, "stat opencode.db")

	oc.UpdateSessionTime(t, "wal-session", 1779015630000)
	oc.ReplaceTextContent(
		t, "wal-session",
		"changed prompt", "changed answer",
		1779015600000,
	)
	// The commit must have landed in the WAL only; a main-file change would
	// mean this test no longer exercises the WAL-awareness of the gate.
	after, err := os.Stat(dbPath)
	require.NoError(t, err, "stat opencode.db after WAL write")
	require.Equal(t, before.Size(), after.Size(),
		"main DB file size must stay untouched by a WAL-mode commit")
	require.Equal(t, before.ModTime(), after.ModTime(),
		"main DB file mtime must stay untouched by a WAL-mode commit")

	stats = env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "second sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced,
		"a WAL-only container change must still be re-emitted")
	assertMessageContent(
		t, env.DB, "opencode:wal-session",
		"changed prompt", "changed answer",
	)
}

// TestSyncEngineOpenCodeSQLiteCwdFilteredContainerStaysUntrusted pins the
// promotion invariant against the cwd allow-list: a session that parses but
// is vetoed by the filter was deliberately not persisted, so its container
// was not fully verified and must never be trusted. A later sync must
// re-verify the container (no gate skips) instead of hiding the vetoed
// session behind the trusted state.
func TestSyncEngineOpenCodeSQLiteCwdFilteredContainerStaysUntrusted(
	t *testing.T,
) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {root},
		},
		Machine:            "local",
		IncludeCwdPrefixes: []string{"/home/user/code/keep-app"},
	})
	oc := syncenv.CreateOpenCodeDB(t, root)
	oc.AddProject(t, "proj-keep", "/home/user/code/keep-app")
	oc.AddProject(t, "proj-drop", "/home/user/code/drop-app")
	seedOpenCodeSQLiteTextSession(
		t, oc, "proj-keep", "keep-session",
		1779012000000, 1779012030000,
		"keep prompt", "keep answer",
	)
	seedOpenCodeSQLiteTextSession(
		t, oc, "proj-drop", "drop-session",
		1779012100000, 1779012130000,
		"drop prompt", "drop answer",
	)

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "first sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced, "only the allowed session is written")

	stats = engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "second sync aborted: %+v", stats)
	// Exactly one skip: the persisted allowed session rides its own
	// per-session freshness check. The vetoed session was never written, so
	// it has no stored row to be fresh against and must be processed again.
	// A trusted-container gate skip would cover both sessions and make this
	// 2, which is the promotion violation this test exists to catch.
	assert.Equal(t, 1, stats.Skipped,
		"a container with cwd-vetoed sessions must not be gate-skipped: "+
			"only the persisted session may skip, and only on its own "+
			"per-session freshness")

	kept, err := database.GetSessionFull(
		t.Context(), "opencode:keep-session",
	)
	require.NoError(t, err)
	assert.NotNil(t, kept, "allowed session must be archived")
	dropped, err := database.GetSessionFull(
		t.Context(), "opencode:drop-session",
	)
	require.NoError(t, err)
	assert.Nil(t, dropped, "vetoed session must stay out of the archive")
}

// TestSyncEngineOpenCodeSQLiteCutoffPassMustNotTrustContainer guards the
// gate's promotion rule: a cutoff-filtered pass discovers the container but
// processes none of its sessions, so it has verified nothing and a later
// full sync must still parse and write them.
func TestSyncEngineOpenCodeSQLiteCutoffPassMustNotTrustContainer(
	t *testing.T,
) {
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "proj", "/home/user/code/opencode-app")
	seedOpenCodeSQLiteTextSession(
		t, oc, "proj", "filtered-session",
		1779012000000, 1779012030000,
		"first prompt", "first answer",
	)

	future := time.Now().Add(24 * time.Hour)
	scans := opencode.OpenCodeContainerChildScans()
	stats := env.Engine.SyncAllSince(t.Context(), future, nil)
	require.False(t, stats.Aborted, "cutoff sync aborted: %+v", stats)
	assert.Equal(t, 0, stats.Synced, "future cutoff filters every source")
	assert.Equal(t, int64(1), opencode.OpenCodeContainerChildScans()-scans)

	stats = env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "full sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced,
		"a cutoff-filtered pass must not mark the container verified")
	assertMessageContent(
		t, env.DB, "opencode:filtered-session",
		"first prompt", "first answer",
	)
}

// TestSyncEngineOpenCodeStorageUntouchedSessionSkipsReparse pins the
// per-session freshness gate for file-backed storage sessions: once a pass
// has written (or verified) a session, an untouched session must skip
// before fingerprinting and parsing on every later pass — including the
// very next one after the write. The part file is made unreadable for the
// gated pass, so any attempt to re-read the tree would surface as a
// failure instead of a skip.
func TestSyncEngineOpenCodeStorageUntouchedSessionSkipsReparse(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	const sessionID = "oc-storage-gated"
	storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/oc-app", "Storage Gated",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"gated storage reply", 1704067201000,
	)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "first sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced, "first sync writes the session")

	// The write pass itself promotes the session's stat signature, so
	// the very next pass must already gate-skip it.
	require.NoError(t, os.Chmod(partPath, 0o000), "make part unreadable")
	t.Cleanup(func() {
		_ = os.Chmod(partPath, 0o644)
	})

	stats = env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "gated sync aborted: %+v", stats)
	assert.Equal(t, 0, stats.Failed,
		"gated pass must not re-read message or part files")
	assert.Equal(t, 1, stats.Skipped,
		"verified-unchanged session must skip before parse")
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID, "gated storage reply",
	)
}

// TestSyncEngineOpenCodeStorageAppendedMessageReemitsSession covers the
// streaming case through the gate: a new message/part appended after the
// session was trusted changes its stat signature, so the session re-parses
// and re-emits exactly once, then settles back to skipping.
func TestSyncEngineOpenCodeStorageAppendedMessageReemitsSession(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	const sessionID = "oc-storage-append"
	storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/oc-app", "Storage Append",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"first storage reply", 1704067201000,
	)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "first sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced, "first sync writes the session")
	stats = env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "second sync aborted: %+v", stats)
	assert.Equal(t, 0, stats.Synced, "verification pass drops the unchanged session")

	storage.AddMessage(
		t, sessionID, "msg-b1", "assistant",
		1704067202000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-b1", "part-b1",
		"second storage reply", 1704067202000,
	)

	stats = env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "append sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced,
		"appended message must re-emit the session")
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"first storage reply", "second storage reply",
	)
}

// TestSyncEngineOpenCodeStorageWatcherEventDoesNotRewriteUnchanged pins the
// watcher path for file-backed storage sessions: a changed-path event that
// resolves to a session whose parse output is already stored must not
// rewrite it. Message/part events used to force-parse, which bypassed
// dropUnchangedSharedSQLiteResults and rewrote the whole session (bumping
// local_modified_at and amplifying remote pushes) on every streamed append
// or spurious event re-fire.
func TestSyncEngineOpenCodeStorageWatcherEventDoesNotRewriteUnchanged(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	const sessionID = "oc-storage-watch-unchanged"
	storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/oc-app", "Storage Watch",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"steady storage reply", 1704067201000,
	)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "first sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced, "first sync writes the session")
	fullID := "opencode:" + sessionID
	// Fix the initial watermark so a rewrite differs even within one millisecond.
	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET local_modified_at = ? WHERE id = ?",
			"2000-01-01T00:00:00.000Z", fullID,
		)
		return err
	}))
	before := openCodeLocalModifiedSnapshot(t, env.DB, fullID)

	env.Engine.SyncPaths([]string{partPath})

	after := openCodeLocalModifiedSnapshot(t, env.DB, fullID)
	assert.Equal(t, before[fullID], after[fullID],
		"an event on an unchanged session must not rewrite it")
	assertMessageContent(
		t, env.DB, fullID, "steady storage reply",
	)

	storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"updated storage reply", 1704067203000,
	)
	env.Engine.SyncPaths([]string{partPath})

	assertMessageContent(
		t, env.DB, fullID, "updated storage reply",
	)
	final := openCodeLocalModifiedSnapshot(t, env.DB, fullID)
	assert.NotEqual(t, after[fullID], final[fullID],
		"a real content change must rewrite the session")
}

type openCodeStorageParseCountingProvider struct {
	parser.Provider
	parseCalls atomic.Int64
}

func (p *openCodeStorageParseCountingProvider) Parse(
	ctx context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	p.parseCalls.Add(1)
	return p.Provider.Parse(ctx, req)
}

type openCodeStorageParseCountingFactory struct {
	provider *openCodeStorageParseCountingProvider
}

func (f openCodeStorageParseCountingFactory) Definition() parser.AgentDef {
	return f.provider.Definition()
}

func (f openCodeStorageParseCountingFactory) Capabilities() parser.Capabilities {
	return f.provider.Capabilities()
}

func (f openCodeStorageParseCountingFactory) NewProvider(
	parser.ProviderConfig,
) parser.Provider {
	return f.provider
}

type parseCountingProvider struct {
	parser.Provider
	parseCalls atomic.Int64
}

func (p *parseCountingProvider) Parse(
	ctx context.Context, req parser.ParseRequest,
) (parser.ParseOutcome, error) {
	p.parseCalls.Add(1)
	return p.Provider.Parse(ctx, req)
}

func (p *parseCountingProvider) DiscoverEach(
	ctx context.Context, yield func(parser.SourceRef) error,
) error {
	discoverer, ok := p.Provider.(parser.StreamingDiscoverer)
	if !ok {
		return errors.New("provider does not support streaming discovery")
	}
	return discoverer.DiscoverEach(ctx, yield)
}

type parseCountingFactory struct {
	provider *parseCountingProvider
}

func (f parseCountingFactory) Definition() parser.AgentDef {
	return f.provider.Definition()
}

func (f parseCountingFactory) Capabilities() parser.Capabilities {
	return f.provider.Capabilities()
}

func (f parseCountingFactory) NewProvider(
	parser.ProviderConfig,
) parser.Provider {
	return f.provider
}

func TestSyncAllCrushSkipsUnchangedSessionBeforeParse(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	crushPath := filepath.Join(root, parser.CrushDBName)
	source, err := sql.Open("sqlite3", crushPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	_, err = source.ExecContext(t.Context(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			parent_session_id TEXT,
			title TEXT NOT NULL,
			message_count INTEGER NOT NULL DEFAULT 0,
			prompt_tokens INTEGER NOT NULL DEFAULT 0,
			completion_tokens INTEGER NOT NULL DEFAULT 0,
			cost REAL NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);
		CREATE TABLE messages (
			id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			parts TEXT NOT NULL,
			model TEXT,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		);
		INSERT INTO sessions (
			id, title, message_count, created_at, updated_at
		) VALUES ('stable', 'Stable session', 1, 1789093626, 1789093626);
		INSERT INTO messages (
			id, session_id, role, parts, created_at, updated_at
		) VALUES (
			'message-1', 'stable', 'user',
			'[{"type":"text","data":{"text":"Keep this session."}}]',
			1789093626, 1789093626
		);
	`)
	require.NoError(t, err)

	innerFactory, ok := providers.FactoryByType(parser.AgentCrush)
	require.True(t, ok, "Crush provider factory registered")
	inner := innerFactory.NewProvider(parser.ProviderConfig{
		Roots:   []string{root},
		Machine: "local",
	})
	counting := &parseCountingProvider{Provider: inner}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCrush: {root},
		},
		Machine: "local",
		ProviderFactories: []parser.ProviderFactory{
			parseCountingFactory{provider: counting},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCrush: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	first := engine.SyncAll(t.Context(), nil)
	require.False(t, first.Aborted, "first sync aborted: %+v", first)
	require.Equal(t, 1, first.Synced, "first sync writes the session")
	require.Equal(t, int64(1), counting.parseCalls.Load())

	second := engine.SyncAll(t.Context(), nil)
	require.False(t, second.Aborted, "second sync aborted: %+v", second)
	assert.Zero(t, second.Synced, "unchanged session must not be rewritten")
	assert.Equal(t, int64(1), counting.parseCalls.Load(),
		"unchanged session must be skipped before parsing")

	engine.SyncPaths([]string{crushPath + "#stable"})
	assert.Equal(t, int64(1), counting.parseCalls.Load(),
		"an unchanged session path must use the stored fingerprint")
}

// A fresh engine has no in-memory storage-tree trust, so it fingerprints each
// legacy OpenCode session once. The persisted source metadata must then prove
// an unchanged session fresh without parsing the storage tree a second time.
func TestSyncAllOpenCodeStorageColdStartSkipsUnchangedParse(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	const sessionID = "oc-storage-cold-start"
	sessionPath := storage.AddSession(
		t, "global", sessionID,
		"/workspace/oc-app", "Storage Cold Start",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"steady storage reply", 1704067201000,
	)

	first := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, first.Aborted, "first sync aborted: %+v", first)
	require.Equal(t, 1, first.Synced, "first sync writes the session")

	innerFactory, ok := providers.FactoryByType(parser.AgentOpenCode)
	require.True(t, ok, "OpenCode provider factory registered")
	inner := innerFactory.NewProvider(parser.ProviderConfig{
		Roots:   []string{env.OpencodeDir},
		Machine: "local",
	})
	counting := &openCodeStorageParseCountingProvider{Provider: inner}
	restarted := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {env.OpencodeDir},
		},
		Machine: "local",
		ProviderFactories: []parser.ProviderFactory{
			openCodeStorageParseCountingFactory{provider: counting},
		},
	})
	t.Cleanup(restarted.Close)

	stats := restarted.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "restart sync aborted: %+v", stats)
	assert.Zero(t, stats.Synced, "unchanged restart must not rewrite the session")
	assert.Zero(t, counting.parseCalls.Load(),
		"unchanged restart must stop after fingerprinting")

	stored, err := env.DB.GetSessionFull(t.Context(), "opencode:"+sessionID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NotNil(t, stored.FileSize, "stored file_size")
	info, err := os.Stat(sessionPath)
	require.NoError(t, err)
	assert.Equal(t, info.Size(), *stored.FileSize,
		"stored file_size must match the fingerprinted session JSON")
}

// TestSyncEngineOpenCodeStorageStatIdenticalEventStillReemits pins the
// gate's safety boundary on the watcher path: a child rewritten in place
// with the same size and a restored mtime is invisible to the stat
// signature, but the event names the change, so classification must
// invalidate the session's trust and the next parse must re-emit the new
// content.
func TestSyncEngineOpenCodeStorageStatIdenticalEventStillReemits(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	const sessionID = "oc-storage-stat-twin"
	storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/oc-app", "Storage Stat Twin",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"stat twin reply AAAA", 1704067201000,
	)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "first sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced, "first sync writes the session")
	stats = env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "second sync aborted: %+v", stats)
	assert.Equal(t, 0, stats.Synced, "verification pass drops the unchanged session")

	beforeInfo, err := os.Stat(partPath)
	require.NoError(t, err, "stat part before rewrite")
	// Same-length replacement text keeps the part file size stable, and the
	// mtime is restored below, so only the event says anything changed.
	storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"stat twin reply BBBB", 1704067201000,
	)
	afterInfo, err := os.Stat(partPath)
	require.NoError(t, err, "stat part after rewrite")
	require.Equal(t, beforeInfo.Size(), afterInfo.Size(),
		"fixture must keep the part size stable for this test")
	setFileMtime(t, partPath, beforeInfo.ModTime().UnixNano())

	env.Engine.SyncPaths([]string{partPath})

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID, "stat twin reply BBBB",
	)
}

func TestSyncEngineOpenCodeStorageSameMtimeContentChangeUsesFingerprint(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	sessionPath := storage.AddSession(
		t, "proj", "same-mtime-hash",
		"/home/user/code/opencode-app", "Hash Guard",
		1779012000000, 1779012030000,
	)
	storage.AddMessage(
		t, "same-mtime-hash", "msg-user", "user",
		1779012000000, nil,
	)
	userPartPath := storage.AddTextPart(
		t, "same-mtime-hash", "msg-user", "part-user",
		"original prompt", 1779012000000,
	)
	storage.AddMessage(
		t, "same-mtime-hash", "msg-assistant", "assistant",
		1779012000001, nil,
	)
	storage.AddTextPart(
		t, "same-mtime-hash", "msg-assistant", "part-assistant",
		"original answer", 1779012000001,
	)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "first sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced, "first sync writes the storage session")
	sessionID := "opencode:same-mtime-hash"
	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "UPDATE sessions SET local_modified_at = ? WHERE id = ?", "2000-01-01T00:00:00.000Z", sessionID)
		return err
	}))
	assertMessageContent(
		t, env.DB, sessionID, "original prompt", "original answer",
	)
	before := openCodeStoredSession(t, env.DB, sessionID)
	require.NotNil(t, before.FileMtime, "file_mtime before rewrite")
	require.NotNil(t, before.FileHash, "file_hash before rewrite")
	require.NotNil(t, before.LocalModifiedAt,
		"local_modified_at before rewrite")

	storage.AddSession(
		t, "proj", "same-mtime-hash",
		"/home/user/code/opencode-app",
		"Hash Guard with same-mtime metadata padding",
		1779012000000, 1779012030000,
	)
	storage.AddTextPart(
		t, "same-mtime-hash", "msg-user", "part-user",
		"changed prompt with different fingerprint",
		1779012000000,
	)
	setFileMtime(t, sessionPath, *before.FileMtime)
	setFileMtime(t, userPartPath, *before.FileMtime)

	stats = env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "second sync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced,
		"same-mtime storage fingerprint changes must be rewritten")
	assertMessageContent(
		t, env.DB, sessionID,
		"changed prompt with different fingerprint", "original answer",
	)
	after := openCodeStoredSession(t, env.DB, sessionID)
	require.NotNil(t, after.FileMtime, "file_mtime after rewrite")
	require.NotNil(t, after.FileHash, "file_hash after rewrite")
	require.NotNil(t, after.LocalModifiedAt,
		"local_modified_at after rewrite")
	assert.Equal(t, *before.FileMtime, *after.FileMtime,
		"same-mtime rewrite keeps the OpenCode storage source mtime")
	assert.NotEqual(t, *before.FileHash, *after.FileHash,
		"changed child content must change the storage fingerprint")
	assert.Greater(t, *after.LocalModifiedAt, *before.LocalModifiedAt,
		"successful rewrite must bump local_modified_at for push windows")
}

func TestWatcherOverflowReverifiesSameStatOpenCodeStorage(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	storage.AddSession(
		t, "proj", "overflow-same-stat",
		"/home/user/code/opencode-app", "Overflow Guard",
		1779012000000, 1779012030000,
	)
	storage.AddMessage(
		t, "overflow-same-stat", "msg-user", "user",
		1779012000000, nil,
	)
	partPath := storage.AddTextPart(
		t, "overflow-same-stat", "msg-user", "part-user",
		"original prompt", 1779012000000,
	)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	require.Equal(t, 1, stats.Synced)
	const sessionID = "opencode:overflow-same-stat"
	assertMessageContent(t, env.DB, sessionID, "original prompt")
	partInfo, err := os.Stat(partPath)
	require.NoError(t, err)

	storage.AddTextPart(
		t, "overflow-same-stat", "msg-user", "part-user",
		"modified prompt", 1779012000000,
	)
	require.NoError(t, os.Chtimes(partPath, partInfo.ModTime(), partInfo.ModTime()))
	rewrittenInfo, err := os.Stat(partPath)
	require.NoError(t, err)
	require.Equal(t, partInfo.Size(), rewrittenInfo.Size())
	require.Equal(t, partInfo.ModTime(), rewrittenInfo.ModTime())

	err = env.Engine.ReconcileWatchRootsAfterLostEvents(t.Context(), nil, true)
	require.NoError(t, err)
	result := env.Engine.LastReconciliationResult()
	assert.True(t, result.Complete)
	assert.Equal(t, 1, result.Metrics.MaxRehydratedSources,
		"overflow recovery must reparse event-sensitive storage sessions")
	assertMessageContent(t, env.DB, sessionID, "modified prompt")
}

// TestNativeDropTrustRevocationReverifiesSameStatOpenCodeStorage covers the
// per-root reconciliation that follows a native FSEvents drop. It does not
// clear archive-wide caches the way lost-events recovery does, so on its own
// it trusts a storage session whose child was rewritten with the same size and
// mtime. Revoking event-dependent trust first, as the watcher does after a
// drop, must make that same scoped reconciliation re-read the session.
func TestNativeDropTrustRevocationReverifiesSameStatOpenCodeStorage(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	storage.AddSession(
		t, "proj", "drop-same-stat",
		"/home/user/code/opencode-app", "Drop Guard",
		1779012000000, 1779012030000,
	)
	storage.AddMessage(
		t, "drop-same-stat", "msg-user", "user",
		1779012000000, nil,
	)
	partPath := storage.AddTextPart(
		t, "drop-same-stat", "msg-user", "part-user",
		"original prompt", 1779012000000,
	)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	require.Equal(t, 1, stats.Synced)
	const sessionID = "opencode:drop-same-stat"
	assertMessageContent(t, env.DB, sessionID, "original prompt")
	partInfo, err := os.Stat(partPath)
	require.NoError(t, err)

	storage.AddTextPart(
		t, "drop-same-stat", "msg-user", "part-user",
		"modified prompt", 1779012000000,
	)
	require.NoError(t, os.Chtimes(partPath, partInfo.ModTime(), partInfo.ModTime()))
	rewrittenInfo, err := os.Stat(partPath)
	require.NoError(t, err)
	require.Equal(t, partInfo.Size(), rewrittenInfo.Size())
	require.Equal(t, partInfo.ModTime(), rewrittenInfo.ModTime())

	roots := []string{env.OpencodeDir}
	require.NoError(t, env.Engine.ReconcileWatchRoots(t.Context(), roots, false))
	assertMessageContent(t, env.DB, sessionID, "original prompt")

	env.Engine.InvalidateEventDependentTrust()
	require.NoError(t, env.Engine.ReconcileWatchRoots(t.Context(), roots, false))
	assert.True(t, env.Engine.LastReconciliationResult().Complete)
	assertMessageContent(t, env.DB, sessionID, "modified prompt")
}

func TestSyncEngineKiroSQLiteUpdatePaths(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKiro)
	ks := syncenv.CreateKiroSQLiteDB(t, env.KiroDir)

	const (
		createdAt = int64(1779012000000)
		updatedAt = int64(1779012030000)
	)
	standardPayload := syncenv.ReadKiroSQLiteFixture(t, "standard_payload.json")
	overlapPayload := syncenv.ReadKiroSQLiteFixture(t, "overlap_payload.json")
	malformedPayload := syncenv.ReadKiroSQLiteFixture(t, "malformed_payload.txt")

	for _, id := range []string{
		"full-sync-session",
		"physical-path-session",
		"virtual-path-session",
		"malformed-session",
	} {
		ks.AddSession(
			t, "/home/user/code/kiro-app", id,
			standardPayload, createdAt, updatedAt,
		)
	}

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 4, Synced: 4, Skipped: 0,
	})
	assertSessionProject(t, env.DB, "kiro:full-sync-session", "kiro_app")
	syncenv.AssertSessionMessageCount(t, env.DB, "kiro:full-sync-session", 4)
	source := env.Engine.FindSourceFile(t.Context(), "kiro:full-sync-session")
	want := filepath.Join(env.KiroDir, "data.sqlite3") + "#full-sync-session"
	require.Equal(t, want, source)
	got, wantMtime := env.Engine.SourceMtime(t.Context(), "kiro:full-sync-session"), updatedAt*1_000_000
	require.Equal(t, wantMtime, got)
	assertMessageContent(t, env.DB, "kiro:physical-path-session",
		"Build the Kiro parser",
		"I can do that.",
		"Read the source first",
		"[Bash: execute_bash]",
	)
	assertMessageContent(t, env.DB, "kiro:virtual-path-session",
		"Build the Kiro parser",
		"I can do that.",
		"Read the source first",
		"[Bash: execute_bash]",
	)

	// A second full sync with the Kiro DB unchanged must not rewrite the row
	// (Synced stays 0). After the initial fan-out, unchanged Kiro SQLite
	// sources are accounted as the single provider DB path.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 0, Skipped: 0,
	})

	ks.UpdateSession(t, "full-sync-session", overlapPayload, 1779015610000)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1, Skipped: 0,
	})
	syncenv.AssertSessionMessageCount(t, env.DB, "kiro:full-sync-session", 2)

	ks.UpdateSession(t, "physical-path-session", overlapPayload, 1779015620000)
	env.Engine.SyncPaths([]string{ks.Path})

	syncenv.AssertSessionMessageCount(t, env.DB, "kiro:physical-path-session", 2)
	assertMessageContent(t, env.DB, "kiro:physical-path-session",
		"Current store should win",
		"Using the SQLite version.",
	)

	ks.UpdateSession(t, "virtual-path-session", overlapPayload, 1779015630000)
	env.Engine.SyncPaths([]string{
		kiro.KiroSQLiteVirtualPath(ks.Path, "virtual-path-session"),
	})

	syncenv.AssertSessionMessageCount(t, env.DB, "kiro:virtual-path-session", 2)
	assertMessageContent(t, env.DB, "kiro:virtual-path-session",
		"Current store should win",
		"Using the SQLite version.",
	)

	ks.UpdateSession(t, "malformed-session", malformedPayload, 1779015640000)
	// Kiro is provider-authoritative: the database is rediscovered and
	// re-parsed (TotalSessions counts the source), but the malformed payload
	// yields no parseable session, so the source is reported failed and the
	// previously archived session is preserved.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 0, Skipped: 0, Failed: 1,
	})
	syncenv.AssertSessionMessageCount(t, env.DB, "kiro:malformed-session", 4)
}

func TestSyncEngineKiroSQLiteCurrentStoreShadowsLegacy(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKiro)
	ks := syncenv.CreateKiroSQLiteDB(t, env.KiroDir)
	ks.AddSession(
		t, "/home/user/code/current-kiro", "overlap-session",
		syncenv.ReadKiroSQLiteFixture(t, "overlap_payload.json"),
		1779015600000, 1779015610000,
	)
	writeLegacyKiroSession(
		t, env.KiroDir, "overlap-session",
		"legacy should not win",
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1, Skipped: 0,
	})
	assertSessionProject(t, env.DB, "kiro:overlap-session", "current_kiro")

	// Kiro is provider-authoritative: the current-store database is
	// rediscovered and re-parsed on every full sync, but an unchanged row is
	// dropped from the write batch (Synced stays 0) instead of being rewritten
	// and recounted. The legacy file stays shadowed throughout.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 0, Skipped: 0,
	})
	sess, err := env.DB.GetSessionFull(
		t.Context(), "kiro:overlap-session",
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "expected sqlite-backed session")
	require.NotNil(t, sess.FilePath, "expected sqlite-backed session")
	require.Contains(t, *sess.FilePath, "data.sqlite3#overlap-session", "expected sqlite-backed session, got %+v", sess)

	legacyPath := filepath.Join(env.KiroDir, "overlap-session.jsonl")
	env.Engine.SyncPaths([]string{legacyPath})
	sess, err = env.DB.GetSessionFull(
		t.Context(), "kiro:overlap-session",
	)
	require.NoError(t, err, "GetSessionFull after legacy event")
	require.NotNil(t, sess, "legacy event replaced sqlite-backed session")
	require.NotNil(t, sess.FilePath, "legacy event replaced sqlite-backed session")
	require.Contains(t, *sess.FilePath, "data.sqlite3#overlap-session", "legacy event replaced sqlite-backed session: %+v", sess)
}

func TestSyncEngineKiroFullParseReplacesMessages(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKiro)
	rawID := "sess_0123456789abcdef"
	path := filepath.Join(env.KiroDir, "workspace", rawID, "messages.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(strings.Join([]string{
		`{"payload":{"type":"user","content":"first"}}`,
		`{"payload":{"type":"assistant","content":"second"}}`,
	}, "\n")+"\n"), 0o644))
	env.Engine.SyncPaths([]string{path})
	syncenv.AssertSessionMessageCount(t, env.DB, "kiro:"+rawID, 2)
	require.NoError(t, os.WriteFile(path, []byte(
		`{"payload":{"type":"user","content":"rewritten"}}`+"\n",
	), 0o644))
	future := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, future, future))
	env.Engine.SyncPaths([]string{path})
	syncenv.AssertSessionMessageCount(t, env.DB, "kiro:"+rawID, 1)
}

func TestSyncEngineKiroSameStatMetadataRewriteIsDetected(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKiro)
	rawID := "sess_0123456789abcdef"
	path := filepath.Join(env.KiroDir, "workspace", rawID, "messages.jsonl")
	sidecar := filepath.Join(filepath.Dir(path), "session.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"payload":{"type":"user","content":"hello"}}`+"\n",
	), 0o644))
	require.NoError(t, os.WriteFile(sidecar, []byte(`{"title":"A"}`), 0o644))
	stamp := time.Unix(1_700_000_000, 0)
	require.NoError(t, os.Chtimes(path, stamp, stamp))
	require.NoError(t, os.Chtimes(sidecar, stamp, stamp))

	initial := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, initial.Aborted)
	before, err := env.DB.GetSessionFull(t.Context(), "kiro:"+rawID)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.SessionName)
	assert.Equal(t, "A", *before.SessionName)

	require.NoError(t, os.WriteFile(sidecar, []byte(`{"title":"B"}`), 0o644))
	require.NoError(t, os.Chtimes(sidecar, stamp, stamp))
	updated := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, updated.Aborted)
	after, err := env.DB.GetSessionFull(t.Context(), "kiro:"+rawID)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.SessionName)
	assert.Equal(t, "B", *after.SessionName)
}

func TestSyncEngineKiroEmptyCurrentRewritePreservesArchive(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKiro)
	rawID := "sess_0123456789abcdef"
	path := filepath.Join(env.KiroDir, "workspace", rawID, "messages.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"payload":{"type":"user","content":"keep this"}}`+"\n",
	), 0o644))
	env.Engine.SyncPaths([]string{path})

	require.NoError(t, os.WriteFile(path, []byte(
		`{"payload":{"type":"session_metadata","content":"not a message"}}`+"\n",
	), 0o644))
	future := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, future, future))
	env.Engine.SyncPaths([]string{path})

	active, err := env.DB.GetSession(t.Context(), "kiro:"+rawID)
	require.NoError(t, err)
	assert.NotNil(t, active, "an empty current rewrite must preserve the archive")
	assertMessageContent(t, env.DB, "kiro:"+rawID, "keep this")
}

func TestSyncRootsSinceKiroLegacyShadowedBySQLiteOutsideScope(t *testing.T) {
	t.Parallel()
	legacyRoot := t.TempDir()
	sqliteRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(
		t, parser.AgentKiro, []string{legacyRoot, sqliteRoot},
	)

	ks := syncenv.CreateKiroSQLiteDB(t, sqliteRoot)
	ks.AddSession(
		t, "/home/user/code/current-kiro", "overlap-session",
		syncenv.ReadKiroSQLiteFixture(t, "overlap_payload.json"),
		1779015600000, 1779015610000,
	)
	writeLegacyKiroSession(
		t, legacyRoot, "overlap-session",
		"legacy should not be imported",
	)

	stats := env.Engine.SyncRootsSince(
		t.Context(), []string{legacyRoot}, time.Time{}, nil,
	)
	assert.Equal(t, 0, stats.TotalSessions, "total sessions")
}

func TestSyncEngineKiroPartialSQLitePreservesShadowedAndMarksRemovedSourceMissing(
	t *testing.T,
) {
	t.Parallel()
	winnerRoot := t.TempDir()
	partialRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(
		t, parser.AgentKiro, []string{winnerRoot, partialRoot},
	)
	winner := syncenv.CreateKiroSQLiteDB(t, winnerRoot)
	partial := syncenv.CreateKiroSQLiteDB(t, partialRoot)
	fixture := syncenv.ReadKiroSQLiteFixture(t, "overlap_payload.json")
	winner.AddSession(t, "/home/user/code/winner", "shadowed", fixture, 1779015600000, 1779015610000)
	partial.AddSession(t, "/home/user/code/partial", "shadowed", fixture, 1779015600000, 1779015610000)
	partial.AddSession(t, "/home/user/code/partial", "removed", fixture, 1779015600000, 1779015610000)

	initial := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	activeShadowed, err := env.DB.GetSession(t.Context(), "kiro:shadowed")
	require.NoError(t, err)
	require.NotNil(t, activeShadowed)
	activeRemoved, err := env.DB.GetSession(t.Context(), "kiro:removed")
	require.NoError(t, err)
	require.NotNil(t, activeRemoved)

	_, err = partial.DB.ExecContext(t.Context(),
		`DELETE FROM conversations_v2 WHERE conversation_id = ?`, "removed",
	)
	require.NoError(t, err)
	env.Engine.SyncPaths([]string{partial.Path})

	activeRemoved, err = env.DB.GetSession(t.Context(), "kiro:removed")
	require.NoError(t, err)
	assert.NotNil(t, activeRemoved,
		"a removed member must remain browsable")
	archivedRemoved, err := env.DB.GetSessionFull(
		t.Context(), "kiro:removed",
	)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, archivedRemoved)
	activeShadowed, err = env.DB.GetSession(t.Context(), "kiro:shadowed")
	require.NoError(t, err)
	assert.NotNil(t, activeShadowed)
}

func TestSyncRootsSinceKiroPreservesOutOfScopeWinnerAfterSQLiteRemoval(
	t *testing.T,
) {
	t.Parallel()
	winnerRoot := t.TempDir()
	partialRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(
		t, parser.AgentKiro, []string{winnerRoot, partialRoot},
	)
	rawID := "sess_0123456789abcdef"
	partial := syncenv.CreateKiroSQLiteDB(t, partialRoot)
	partial.AddSession(
		t, "/home/user/code/partial", rawID,
		syncenv.ReadKiroSQLiteFixture(t, "overlap_payload.json"),
		1779015600000, 1779015610000,
	)
	current := filepath.Join(winnerRoot, "workspace", rawID, "messages.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(current), 0o755))
	require.NoError(t, os.WriteFile(
		current,
		[]byte(`{"payload":{"type":"user","content":"current"}}`+"\n"),
		0o644,
	))

	initial := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	active, err := env.DB.GetSession(t.Context(), "kiro:"+rawID)
	require.NoError(t, err)
	require.NotNil(t, active)

	_, err = partial.DB.ExecContext(t.Context(),
		`DELETE FROM conversations_v2 WHERE conversation_id = ?`, rawID,
	)
	require.NoError(t, err)
	env.Engine.SyncRootsSince(
		t.Context(), []string{partialRoot}, time.Time{}, nil,
	)

	active, err = env.DB.GetSession(t.Context(), "kiro:"+rawID)
	require.NoError(t, err)
	assert.NotNil(t, active,
		"an out-of-scope current winner must preserve a removed DB member")
}

func TestSyncRootsSinceKiroArbitratesAcrossConfiguredRootsBeforeProcessing(
	t *testing.T,
) {
	t.Parallel()
	winnerRoot := t.TempDir()
	partialRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(
		t, parser.AgentKiro, []string{winnerRoot, partialRoot},
	)
	rawID := "sess_0123456789abcdef"
	for root, content := range map[string]string{
		winnerRoot:  "configured winner",
		partialRoot: "scoped loser",
	} {
		path := filepath.Join(root, "workspace", rawID, "messages.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(
			fmt.Sprintf(`{"payload":{"type":"user","content":%q}}`, content)+"\n",
		), 0o644))
	}

	initial := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, initial.Aborted)
	assertMessageContent(t, env.DB, "kiro:"+rawID, "configured winner")

	stats := env.Engine.SyncRootsSince(
		t.Context(), []string{partialRoot}, time.Time{}, nil,
	)
	require.False(t, stats.Aborted)
	assertMessageContent(t, env.DB, "kiro:"+rawID, "configured winner")
}

func TestSyncRootsSinceKiroMarksRemovedAllShadowedMemberSourceMissing(
	t *testing.T,
) {
	t.Parallel()
	winnerRoot := t.TempDir()
	partialRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(
		t, parser.AgentKiro, []string{winnerRoot, partialRoot},
	)
	winner := syncenv.CreateKiroSQLiteDB(t, winnerRoot)
	partial := syncenv.CreateKiroSQLiteDB(t, partialRoot)
	fixture := syncenv.ReadKiroSQLiteFixture(t, "overlap_payload.json")
	winner.AddSession(t, "/home/user/code/winner", "shadowed", fixture, 1779015600000, 1779015610000)
	partial.AddSession(t, "/home/user/code/partial", "shadowed", fixture, 1779015600000, 1779015610000)
	partial.AddSession(t, "/home/user/code/partial", "removed", fixture, 1779015600000, 1779015610000)

	initial := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	removed, err := env.DB.GetSession(t.Context(), "kiro:removed")
	require.NoError(t, err)
	require.NotNil(t, removed)

	_, err = partial.DB.ExecContext(t.Context(),
		`DELETE FROM conversations_v2 WHERE conversation_id = ?`, "removed",
	)
	require.NoError(t, err)
	stats := env.Engine.SyncRootsSince(
		t.Context(), []string{partialRoot}, time.Time{}, nil,
	)
	require.False(t, stats.Aborted)

	active, err := env.DB.GetSession(t.Context(), "kiro:removed")
	require.NoError(t, err)
	assert.NotNil(t, active,
		"a removed member must remain browsable even when all remaining DB rows are shadowed")
	archived, err := env.DB.GetSessionFull(
		t.Context(), "kiro:removed",
	)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, archived)
}

func TestSyncRootsSinceKiroOverlappingRootsKeepInScopeWinner(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	child := filepath.Join(parent, "nest")
	require.NoError(t, os.MkdirAll(child, 0o755))
	env := syncenv.SetupAgentDirs(
		t, parser.AgentKiro, []string{parent, child},
	)
	rawID := "sess_0123456789abcdef"
	path := filepath.Join(child, rawID, "messages.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(
		`{"payload":{"type":"user","content":"scoped"}}`+"\n",
	), 0o644))

	stats := env.Engine.SyncRootsSince(
		t.Context(), []string{child}, time.Time{}, nil,
	)
	require.False(t, stats.Aborted)

	active, err := env.DB.GetSession(t.Context(), "kiro:"+rawID)
	require.NoError(t, err)
	assert.NotNil(t, active,
		"a physically in-scope winner attributed to an overlapping ancestor root must stay admitted")
}

func TestReconcileWatchRootsKiroDiscoveryFailureDoesNotAbortOtherAgents(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupFocused(t, parser.AgentKiro, parser.AgentClaude)
	rawID := "sess_0123456789abcdef"
	kiroPath := filepath.Join(env.KiroDir, "workspace", rawID, "messages.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(kiroPath), 0o755))
	require.NoError(t, os.WriteFile(kiroPath, []byte(
		`{"payload":{"type":"user","content":"keep"}}`+"\n",
	), 0o644))
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Hello").
		String()
	claudePath := env.WriteClaudeSession(
		t, "claude-project", "claude-session.jsonl", content,
	)
	initial := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	kiroBefore, err := env.DB.GetSession(t.Context(), "kiro:"+rawID)
	require.NoError(t, err)
	require.NotNil(t, kiroBefore)
	claudeBefore, err := env.DB.GetSession(t.Context(), "claude-session")
	require.NoError(t, err)
	require.NotNil(t, claudeBefore)

	require.NoError(t, os.Remove(claudePath))
	require.NoError(t, os.WriteFile(
		filepath.Join(env.KiroDir, "broken.jsonl"), []byte("{}\n"), 0o644,
	))
	require.NoError(t, os.WriteFile(
		filepath.Join(env.KiroDir, "broken.json"), []byte("{"), 0o644,
	))

	err = env.Engine.ReconcileWatchRoots(t.Context(), nil, true)
	require.Error(t, err, "the failed Kiro scope must stay queued for retry")

	claudeMissing, err := env.DB.GetSession(t.Context(), "claude-session")
	require.NoError(t, err)
	assert.NotNil(t, claudeMissing,
		"a missing Claude source must remain browsable")
	claudeArchived, err := env.DB.GetSessionFull(t.Context(), "claude-session")
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, claudeArchived)
	kiroKept, err := env.DB.GetSession(t.Context(), "kiro:"+rawID)
	require.NoError(t, err)
	assert.NotNil(t, kiroKept,
		"Kiro sessions must be preserved when Kiro discovery fails")
}

func TestSyncEngineKiroLegacyOnlySyncPath(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKiro)
	writeLegacyKiroSession(
		t, env.KiroDir, "legacy-only-session",
		"legacy-only should sync",
	)

	legacyPath := filepath.Join(env.KiroDir, "legacy-only-session.jsonl")
	env.Engine.SyncPaths([]string{legacyPath})
	assertSessionProject(
		t, env.DB, "kiro:legacy-only-session", "legacy_kiro",
	)
	syncenv.AssertSessionMessageCount(t, env.DB, "kiro:legacy-only-session", 2)
}

func TestSyncEngineIntegration(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Hello", "/Users/alice/code/my-app").
		AddClaudeAssistant(syncenv.TsEarlyS5, "Hi there!").
		String()

	env.WriteClaudeSessionForProject(
		t, "/Users/alice/code/my-app",
		"test-session.jsonl", content,
	)

	// First sync should parse
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1, Skipped: 0})

	// Verify session was stored
	assertSessionProject(t, env.DB, "test-session", "my_app")
	syncenv.AssertSessionMessageCount(t, env.DB, "test-session", 2)

	// Verify messages
	assertMessageRoles(
		t, env.DB, "test-session", "user", "assistant",
	)

	// Second sync should skip (unchanged files)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 0 + 1, Synced: 0, Skipped: 1})

	// FindSourceFile
	src := env.Engine.FindSourceFile(t.Context(), "test-session")
	assert.NotEmpty(t, src, "FindSourceFile returned empty")
}

func TestReconcileWatchRootsTombstonesSessionsBelowDeletedRoot(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Hello").
		AddClaudeAssistant(syncenv.TsEarlyS5, "Hi there!").
		String()
	deletedRoot := filepath.Join(env.ClaudeDir, "deleted-project")
	env.WriteSession(t, deletedRoot, "deleted-root-session.jsonl", content)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	stored, err := env.DB.GetSession(t.Context(), "deleted-root-session")
	require.NoError(t, err)
	require.NotNil(t, stored)

	require.NoError(t, os.RemoveAll(deletedRoot))
	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.ClaudeDir}, false,
	))

	gone, err := env.DB.GetSession(t.Context(), "deleted-root-session")
	require.NoError(t, err)
	assert.NotNil(t, gone,
		"authoritative watch-root reconciliation must tombstone stored descendants")
}

func TestWatchCatchupDuringScopedUpgrade(t *testing.T) {
	ctx := t.Context()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)
	write := func(id, message string) string {
		return env.WriteClaudeSession(t, "project", id+".jsonl", testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, message).String())
	}
	write("affected", "old")
	write("unchanged", "original")
	write("edited", "initial")
	require.Equal(t, 3, env.Engine.SyncAll(ctx, nil).Synced)
	const v = db.DataVersion
	t.Cleanup(coretest.InstallDataVersionScopesForTest(map[int][]parser.AgentType{v - 1: {}, v: {parser.AgentClaude}}))
	t.Cleanup(coretest.InstallDataVersionSessionScopesForTest(map[int]string{v: "id = 'affected'"}))
	require.NoError(t, env.DB.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET data_version = ?", v-2); err != nil {
			return err
		}
		return db.WriteUserVersion(ctx, tx, v-2)
	}))
	require.NoError(t, env.DB.SetDataVersion(ctx))
	stats, err := env.Engine.SyncWatchBatchThenRun(ctx, filewatch.WatchBatch{FullSync: true, StartupCatchup: true}, &sync.WatchRecoveryScope{AvailableRoots: []string{env.ClaudeDir}}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, stats.Synced)
	assert.Equal(t, 2, stats.Skipped)
	require.Equal(t, v, env.DB.GetSessionDataVersion(ctx, "unchanged"))

	// A changed source can need a write even when its saved rows pass the condition.
	require.NoError(t, env.DB.SetSessionDataVersion(ctx, "edited", v-2))
	path := write("edited", "replacement content")
	_, err = env.DB.Writer().Exec(ctx, `CREATE TRIGGER fail_edit BEFORE INSERT ON messages
 WHEN NEW.session_id='edited' BEGIN SELECT RAISE(FAIL,'injected write failure'); END`)
	require.NoError(t, err)
	require.Error(t, env.Engine.SyncPathsContext(ctx, []string{path}))
	before, err := env.DB.GetAllMessages(ctx, "edited")
	require.NoError(t, err)
	require.Len(t, before, 1)
	assert.Equal(t, "initial", before[0].Content)
	_, err = env.DB.Writer().Exec(ctx, "DROP TRIGGER fail_edit")
	require.NoError(t, err)
	require.Equal(t, 1, env.Engine.SyncAll(ctx, nil).Synced)
	messages, err := env.DB.GetAllMessages(ctx, "edited")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "replacement content", messages[0].Content)
}

func TestReconcileWatchRootsFullNilTombstonesEveryConfiguredLocalRoot(t *testing.T) {
	t.Parallel()
	// The larger case has a missing source on the second reconciliation page.
	for _, total := range []int{3, sync.PageSizeForTest + 1} {
		t.Run(fmt.Sprintf("sessions-%d", total), func(t *testing.T) {
			t.Parallel()
			env := syncenv.SetupAgent(t, parser.AgentClaude)
			paths := make([]string, 0, total)
			for i := range total {
				content := testjsonl.NewSessionBuilder().
					AddClaudeUser(syncenv.TsEarly, fmt.Sprintf("session %d", i)).
					String()
				paths = append(paths, env.WriteClaudeSession(
					t, "full-project", fmt.Sprintf("full-%03d.jsonl", i), content,
				))
			}
			require.Equal(t, total, env.Engine.SyncAll(t.Context(), nil).Synced)
			for _, path := range paths[1:] {
				require.NoError(t, os.Remove(path))
			}

			require.NoError(t, env.Engine.ReconcileWatchRoots(t.Context(), nil, true))

			kept, err := env.DB.GetSession(t.Context(), "full-000")
			require.NoError(t, err)
			require.NotNil(t, kept, "the one retained local source must stay active")
			for i := 1; i < total; i++ {
				gone, err := env.DB.GetSessionFull(t.Context(), fmt.Sprintf("full-%03d", i))
				require.NoError(t, err)
				require.NotNil(t, gone, "full reconciliation keeps missing source %d browsable", i)
				assert.NotNil(t, gone.SourceMissingAt, "missing source %d must be marked", i)
			}
		})
	}
}

func TestReconcileWatchRootsFullExcludesAndPreservesRemoteRoots(t *testing.T) {
	t.Parallel()
	localRoot := t.TempDir()
	remoteRoot := "s3://example-bucket/machine/raw/claude"
	env := syncenv.Setup(t, WithClaudeDirs([]string{localRoot, remoteRoot}))
	localContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "local session").
		String()
	env.WriteClaudeSession(t, "local-project", "local-session.jsonl", localContent)
	remotePath := remoteRoot + "/project/remote-session.jsonl"
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID: "remote-session", Agent: string(parser.AgentClaude),
		Project: "remote-project", Machine: "remote", FilePath: &remotePath,
	}))

	require.NoError(t, env.Engine.ReconcileWatchRoots(t.Context(), nil, true))

	local, err := env.DB.GetSession(t.Context(), "local-session")
	require.NoError(t, err)
	require.NotNil(t, local, "local discovery must still run")
	remote, err := env.DB.GetSession(t.Context(), "remote-session")
	require.NoError(t, err)
	require.NotNil(t, remote, "local watcher recovery must preserve remote ownership")
	assert.Equal(t, 1,
		env.Engine.LastReconciliationResult().Metrics.ExcludedRemoteRoots)
}

func TestReconcileWatchRootsPreservesSameIDReplacementAtNewPath(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	initial := testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, "old").String()
	oldPath := env.WriteClaudeSession(t, "old-project", "moved-session.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	require.NoError(t, os.Remove(oldPath))
	replacement := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "replacement").
		AddClaudeAssistant(syncenv.TsEarlyS5, "still active").
		String()
	newPath := env.WriteClaudeSession(t, "new-project", "moved-session.jsonl", replacement)
	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.ClaudeDir}, false,
	))

	active, err := env.DB.GetSession(t.Context(), "moved-session")
	require.NoError(t, err)
	require.NotNil(t, active)
	assert.Equal(t, newPath, env.DB.GetSessionFilePath(t.Context(), "moved-session"))
	syncenv.AssertSessionMessageCount(t, env.DB, "moved-session", 2)
}

func TestReconcileWatchRootsClaudeDiscoversSymlinkedProjectAndSubagent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	targetRoot := t.TempDir()
	projectDir := "-Users-dev-code-demo"
	sourceProject := filepath.Join(root, projectDir)
	targetProject := filepath.Join(targetRoot, projectDir)
	mainPath := filepath.Join(sourceProject, "session-main.jsonl")
	subagentPath := filepath.Join(
		sourceProject, "session-main", "subagents", "jobs", "job-1",
		"agent-linked.jsonl",
	)
	mainContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "main through symlink").String()
	subagentContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "subagent through symlink").String()
	require.NoError(t, os.MkdirAll(filepath.Dir(
		filepath.Join(targetProject, "session-main.jsonl")), 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(targetProject, "session-main.jsonl"),
		[]byte(mainContent), 0o644,
	))
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(
		targetProject, "session-main", "subagents", "jobs", "job-1",
		"agent-linked.jsonl",
	)), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(
		targetProject, "session-main", "subagents", "jobs", "job-1",
		"agent-linked.jsonl",
	), []byte(subagentContent), 0o644))
	if err := os.Symlink(targetProject, sourceProject); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	mainSession, err := database.GetSession(t.Context(), "session-main")
	require.NoError(t, err)
	require.NotNil(t, mainSession)
	subagentSession, err := database.GetSession(t.Context(), "agent-linked")
	require.NoError(t, err)
	require.NotNil(t, subagentSession)
	assert.Equal(t, mainPath, database.GetSessionFilePath(t.Context(), "session-main"))
	assert.Equal(t, subagentPath, database.GetSessionFilePath(t.Context(), "agent-linked"))
}

func TestReconcileWatchRootsPreservesPersistentClaudeDuplicatePreference(t *testing.T) {
	t.Parallel()
	liveDir := t.TempDir()
	archiveDir := t.TempDir()
	env := syncenv.Setup(t, WithClaudeDirs([]string{liveDir, archiveDir}))
	content := testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, "duplicate").String()
	livePath := env.WriteSession(
		t, liveDir, filepath.Join("live-project", "persistent-duplicate.jsonl"), content,
	)
	archivePath := env.WriteSession(
		t, archiveDir, filepath.Join("archive-project", "persistent-duplicate.jsonl"), content,
	)
	older := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Second)
	require.NoError(t, os.Chtimes(livePath, older, older))
	require.NoError(t, os.Chtimes(archivePath, newer, newer))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	assert.Equal(t, archivePath, env.DB.GetSessionFilePath(t.Context(), "persistent-duplicate"))

	require.NoError(t, os.Remove(archivePath))
	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{archiveDir}, false,
	))

	active, err := env.DB.GetSession(t.Context(), "persistent-duplicate")
	require.NoError(t, err)
	require.NotNil(t, active)
	assert.Equal(t, livePath, env.Engine.FindSourceFile(t.Context(), "persistent-duplicate"),
		"the surviving duplicate remains the resolvable preferred source")
}

func TestReconcileWatchRootsClaudeStoredPreferenceRequiresExactCurrentContent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		invalidate func(*testing.T, *syncenv.Env, string, time.Time)
	}{
		{
			name: "hash mismatch",
			invalidate: func(t *testing.T, _ *syncenv.Env, path string, mtime time.Time) {
				t.Helper()

				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				changed := bytes.Replace(raw, []byte("duplicate"), []byte("changed!!"), 1)
				require.Len(t, changed, len(raw))
				require.NoError(t, os.WriteFile(path, changed, 0o600))
				require.NoError(t, os.Chtimes(path, mtime, mtime))
			},
		},
		{
			name: "stale data version",
			invalidate: func(t *testing.T, env *syncenv.Env, _ string, _ time.Time) {
				t.Helper()

				require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), "exact-current", 0))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			liveDir := t.TempDir()
			archiveDir := t.TempDir()
			env := syncenv.Setup(t, WithClaudeDirs([]string{liveDir, archiveDir}))
			content := testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, "duplicate").String()
			livePath := env.WriteSession(
				t, liveDir, filepath.Join("live", "exact-current.jsonl"), content,
			)
			archivePath := env.WriteSession(
				t, archiveDir, filepath.Join("archive", "exact-current.jsonl"), content,
			)
			base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
			require.NoError(t, os.Chtimes(livePath, base, base))
			archiveMtime := base.Add(time.Second)
			require.NoError(t, os.Chtimes(archivePath, archiveMtime, archiveMtime))
			require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
			assert.Equal(t, archivePath, env.DB.GetSessionFilePath(t.Context(), "exact-current"))

			tc.invalidate(t, env, archivePath, archiveMtime)
			newLiveMtime := archiveMtime.Add(time.Second)
			require.NoError(t, os.Chtimes(livePath, newLiveMtime, newLiveMtime))
			require.NoError(t, env.Engine.ReconcileWatchRoots(
				t.Context(), []string{liveDir, archiveDir}, false,
			))

			assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "exact-current"))
		})
	}
}

func TestReconcileWatchRootsPreservesCodexLiveDuplicatePreference(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentCodex)
	uuid := "b7c8d9e0-7890-4123-8abc-456789012345"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/workspace/project", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "prefer the live transcript").
		String()
	livePath := env.WriteCodexSession(
		t, filepath.Join("2026", "07", "14"),
		"rollout-2026-07-14T12-00-00-"+uuid+".jsonl", content,
	)
	env.WriteSession(
		t, env.CodexDir,
		"rollout-2026-07-14T13-00-00-"+uuid+".jsonl", content,
	)

	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.CodexDir}, false,
	))

	assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid))
}

func TestOpenClawChangedPathKeepsPreferredLegacyDuplicate(t *testing.T) {
	t.Parallel()
	first, second := t.TempDir(), t.TempDir()
	canonical := filepath.Join(first, "main", "sessions", "duplicate.jsonl")
	older := filepath.Join(second, "main", "sessions", "duplicate.jsonl")
	content := strings.Join([]string{
		`{"type":"session","version":3,"id":"duplicate","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"canonical question","timestamp":"2026-09-22T10:00:01Z"}}`,
	}, "\n") + "\n"
	for _, path := range []string{canonical, older} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	newTime := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	oldTime := newTime.Add(-time.Hour)
	require.NoError(t, os.Chtimes(canonical, newTime, newTime))
	require.NoError(t, os.Chtimes(older, oldTime, oldTime))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {second, first}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	assert.Equal(t, canonical, database.GetSessionFilePath(t.Context(), "openclaw:main:duplicate"))
	assertMessageContent(t, database, "openclaw:main:duplicate", "canonical question")
	require.NoError(t, os.WriteFile(older, []byte(strings.ReplaceAll(content, "canonical question", "older duplicate update")), 0o600))
	require.NoError(t, os.Chtimes(older, oldTime, oldTime))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{older}))
	assert.Equal(t, canonical, database.GetSessionFilePath(t.Context(), "openclaw:main:duplicate"))
	assertMessageContent(t, database, "openclaw:main:duplicate", "canonical question")

	require.NoError(t, os.Chtimes(older, newTime, newTime))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{older}))
	assert.Equal(t, canonical, database.GetSessionFilePath(t.Context(), "openclaw:main:duplicate"))
	assertMessageContent(t, database, "openclaw:main:duplicate", "canonical question")

	newestTime := newTime.Add(time.Hour)
	require.NoError(t, os.Chtimes(older, newestTime, newestTime))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{older}))
	assert.Equal(t, older, database.GetSessionFilePath(t.Context(), "openclaw:main:duplicate"))
	assertMessageContent(t, database, "openclaw:main:duplicate", "older duplicate update")
}

func TestReconcileWatchRootsOpenClawUsesCanonicalArchiveOrdering(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionsDir := filepath.Join(root, "main", "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))
	content := strings.Join([]string{
		`{"type":"session","version":3,"id":"archive-order","timestamp":"2026-02-25T10:00:00Z","cwd":"/workspace/project"}`,
		`{"type":"message","id":"m1","timestamp":"2026-02-25T10:00:01Z","message":{"role":"user","content":[{"type":"text","text":"canonical archive"}],"timestamp":"2026-02-25T10:00:01Z"}}`,
	}, "\n") + "\n"
	filenameOlder := filepath.Join(
		sessionsDir,
		"archive-order.jsonl.deleted.2026-01-01T00-00-00.000Z",
	)
	filenameNewer := filepath.Join(
		sessionsDir,
		"archive-order.jsonl.deleted.2026-03-01T00-00-00.000Z",
	)
	require.NoError(t, os.WriteFile(filenameOlder, []byte(content), 0o644))
	require.NoError(t, os.WriteFile(filenameNewer, []byte(content), 0o644))
	mtimeOlder := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	mtimeNewer := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(filenameOlder, mtimeOlder, mtimeOlder))
	require.NoError(t, os.Chtimes(filenameNewer, mtimeNewer, mtimeNewer))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
	assert.Equal(t, filenameNewer,
		database.GetSessionFilePath(t.Context(), "openclaw:main:archive-order"))
}

func TestOpenClawSQLiteSyncConsumesMemberHashWarmCache(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "warm-cache")
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	assertMessageContent(t, database, "openclaw:main:warm-cache", "hello", "old response")

	stats = engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "warm sync aborted: %+v", stats)
	assert.Zero(t, stats.Synced, "unchanged SQLite member should skip")

	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	updateOpenClawSyncSQLiteFixture(t, dbPath, "new response")
	require.NoError(t, os.Chtimes(dbPath, info.ModTime(), info.ModTime()))

	stats = engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "rewritten sync aborted: %+v", stats)
	assertMessageContent(t, database, "openclaw:main:warm-cache", "hello", "new response")
	engine.Close()
}

func TestOpenClawSQLiteSyncConsumesMemberHashFreshEngine(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "fresh-engine")
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	engine.Close()

	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	updateOpenClawSyncSQLiteFixture(t, dbPath, "new response")
	require.NoError(t, os.Chtimes(dbPath, info.ModTime(), info.ModTime()))

	engine = sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	stats = engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "fresh-engine sync aborted: %+v", stats)
	assertMessageContent(t, database, "openclaw:main:fresh-engine", "hello", "new response")
	engine.Close()
}

func TestOpenClawSQLiteSyncKeepsValidSourcesWhenSiblingDatabaseIsUnreadable(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	badDB := filepath.Join(root, "aaa", "agent", "openclaw-agent.sqlite")
	require.NoError(t, os.MkdirAll(filepath.Dir(badDB), 0o755))
	require.NoError(t, os.WriteFile(badDB, []byte("not sqlite"), 0o600))
	syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "sqlite-valid")
	legacyPath := filepath.Join(root, "other", "sessions", "legacy-valid.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o755))
	legacy := strings.Join([]string{
		`{"type":"session","version":3,"id":"legacy-valid","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"legacy question","timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"legacy response"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(legacyPath, []byte(legacy), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)

	engine.SyncAll(t.Context(), nil)

	assertMessageContent(t, database, "openclaw:main:sqlite-valid", "hello", "old response")
	assertMessageContent(t, database, "openclaw:other:legacy-valid",
		"legacy question", "legacy response")
}

func TestOpenClawSQLiteSyncStoresSessionProject(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "stored-project")
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "sync aborted: %+v", stats)
	session, err := database.GetSessionFull(t.Context(), "openclaw:main:stored-project")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "openclaw", session.Agent)
	assert.Equal(t, "project_a", session.Project)
	assert.Equal(t, 2, session.MessageCount)
}

func TestOpenClawSQLiteChangedPathRetainsArchivedMessagesWhenStaleJSONLRemains(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "deleted")
	legacyPath := filepath.Join(root, "main", "sessions", "deleted.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o755))
	require.NoError(t, os.WriteFile(legacyPath, []byte(strings.Join([]string{
		`{"type":"session","version":3,"id":"deleted","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"legacy question","timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"legacy response"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
	}, "\n")+"\n"), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	deleteOpenClawSyncSQLiteSession(t, dbPath, "deleted")

	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbPath}))

	session, err := database.GetSessionFull(t.Context(), "openclaw:main:deleted")
	require.NoError(t, err)
	require.NotNil(t, session)
	syncfixture.AssertSourceMissingState(t, session)
	assertMessageContent(t, database, "openclaw:main:deleted", "hello", "old response")
}

func TestOpenClawSQLiteChangedJSONLEventRetainsSQLiteArchive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "jsonl-event")
	legacyPath := filepath.Join(root, "main", "sessions", "jsonl-event.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o755))
	require.NoError(t, os.WriteFile(legacyPath, []byte(strings.Join([]string{
		`{"type":"session","version":3,"id":"jsonl-event","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"legacy question","timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"legacy response"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
	}, "\n")+"\n"), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	assertMessageContent(t, database, "openclaw:main:jsonl-event", "hello", "old response")

	require.NoError(t, os.Remove(dbPath))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{legacyPath}))

	session, err := database.GetSessionFull(t.Context(), "openclaw:main:jsonl-event")
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.FilePath)
	assert.Equal(t, parser.VirtualSourcePath(dbPath, "main:jsonl-event"), *session.FilePath)
	assert.Nil(t, session.SourceMissingAt)
	assertMessageContent(t, database, "openclaw:main:jsonl-event", "hello", "old response")
}

func TestOpenClawSQLiteFullSyncRetainsSQLiteArchiveOnLookupError(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "jsonl-error")
	legacyPath := filepath.Join(root, "main", "sessions", "jsonl-error.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o755))
	require.NoError(t, os.WriteFile(legacyPath, []byte(strings.Join([]string{
		`{"type":"session","version":3,"id":"jsonl-error","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"legacy question","timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"legacy response"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
	}, "\n")+"\n"), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	assertMessageContent(t, database, "openclaw:main:jsonl-error", "hello", "old response")

	require.NoError(t, os.WriteFile(dbPath, []byte("not sqlite"), 0o600))
	provider, ok := providers.New(parser.AgentOpenClaw, parser.ProviderConfig{
		Roots: []string{root},
	})
	require.True(t, ok)
	resolver, ok := provider.(parser.ReconciliationSourceResolver)
	require.True(t, ok)
	_, found, err := resolver.SourceForReconciliation(
		t.Context(), parser.VirtualSourcePath(dbPath, "main:jsonl-error"), "main",
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "file is not a database")
	assert.False(t, found)

	stats = engine.SyncAll(t.Context(), nil)
	assert.False(t, stats.Aborted, "lookup-error sync aborted: %+v", stats)
	assert.Positive(t, stats.Failed, "lookup error should fail the stale JSONL admission")

	session, err := database.GetSessionFull(t.Context(), "openclaw:main:jsonl-error")
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.FilePath)
	assert.Equal(t, parser.VirtualSourcePath(dbPath, "main:jsonl-error"), *session.FilePath)
	assert.Nil(t, session.SourceMissingAt)
	assert.Nil(t, session.DeletedAt)
	assertMessageContent(t, database, "openclaw:main:jsonl-error", "hello", "old response")
}

func TestReconcileWatchRootsOpenClawRetainsArchivedMessagesWhenStaleJSONLRemains(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "watch-delete")
	legacyPath := filepath.Join(root, "main", "sessions", "watch-delete.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o755))
	require.NoError(t, os.WriteFile(legacyPath, []byte(strings.Join([]string{
		`{"type":"session","version":3,"id":"watch-delete","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"legacy question","timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"legacy response"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
	}, "\n")+"\n"), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	deleteOpenClawSyncSQLiteSession(t, dbPath, "watch-delete")

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))

	session, err := database.GetSessionFull(t.Context(), "openclaw:main:watch-delete")
	require.NoError(t, err)
	require.NotNil(t, session)
	syncfixture.AssertSourceMissingState(t, session)
	assertMessageContent(t, database, "openclaw:main:watch-delete", "hello", "old response")
}

func TestOpenClawSQLiteChangedPathTombstonesOnlyDeletedMember(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "keep")
	syncenv.AddOpenClawSyncSQLiteSession(t, dbPath, "drop")
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	deleteOpenClawSyncSQLiteSession(t, dbPath, "drop")

	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{dbPath}))

	dropped, err := database.GetSessionFull(t.Context(), "openclaw:main:drop")
	require.NoError(t, err)
	require.NotNil(t, dropped)
	syncfixture.AssertSourceMissingState(t, dropped)
	assertMessageContent(t, database, "openclaw:main:keep", "hello", "old response")
}

func TestOpenClawSQLiteChangedPathReplacesValidSiblingBesideMalformedMember(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "good")
	syncenv.AddOpenClawSyncSQLiteSession(t, dbPath, "bad")
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	updateOpenClawSyncSQLiteFixture(t, dbPath, "new response")
	databaseHandle, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = databaseHandle.ExecContext(t.Context(), `
		UPDATE transcript_events SET event_json = '{'
		WHERE session_id = 'bad' AND seq = 1
	`)
	require.NoError(t, err)
	require.NoError(t, databaseHandle.Close())

	_ = engine.SyncPathsContext(t.Context(), []string{dbPath})

	assertMessageContent(t, database, "openclaw:main:good", "hello", "new response")
}

func TestOpenClawSQLiteFullSyncRetainsArchivedMessagesWhenStaleJSONLRemains(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "fallback")
	legacyPath := filepath.Join(root, "main", "sessions", "fallback.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o755))
	legacy := strings.Join([]string{
		`{"type":"session","version":3,"id":"fallback","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"legacy question","timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"legacy response"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(legacyPath, []byte(legacy), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	assertMessageContent(t, database, "openclaw:main:fallback", "hello", "old response")
	require.NoError(t, os.Remove(dbPath))

	stats = engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "fallback sync aborted: %+v", stats)

	messages, err := database.GetMessages(
		t.Context(), "openclaw:main:fallback", 0, 100, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "hello", messages[0].Content)
	assert.Equal(t, "old response", messages[1].Content)
	session, err := database.GetSessionFull(t.Context(), "openclaw:main:fallback")
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.FilePath)
	assert.Equal(t, parser.VirtualSourcePath(dbPath, "main:fallback"), *session.FilePath)
	assert.Nil(t, session.SourceMissingAt)
}

func TestOpenClawSQLiteRemoteFullSyncRetainsArchivedMessagesWhenStaleJSONLRemains(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	dbPath := syncenv.CreateOpenClawSyncSQLiteFixture(t, root, "remote-retain")
	legacyPath := filepath.Join(root, "main", "sessions", "remote-retain.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(legacyPath), 0o755))
	legacy := strings.Join([]string{
		`{"type":"session","version":3,"id":"remote-retain","timestamp":"2026-09-22T10:00:00Z","cwd":"/workspace/project-a"}`,
		`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"legacy question","timestamp":"2026-09-22T10:00:01Z"}}`,
		`{"type":"message","id":"m2","timestamp":"2026-09-22T10:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"legacy response"}],"timestamp":"2026-09-22T10:00:02Z"}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(legacyPath, []byte(legacy), 0o600))

	const logicalRoot = "host:/openclaw"
	rewrite := func(path string) string {
		rel, err := filepath.Rel(root, path)
		if err != nil || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return path
		}
		return logicalRoot + "/" + filepath.ToSlash(rel)
	}
	resolve := func(path string) (string, bool) {
		rel, ok := strings.CutPrefix(path, logicalRoot+"/")
		if !ok || rel == "" {
			return "", false
		}
		return filepath.Join(root, filepath.FromSlash(rel)), true
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs:          map[parser.AgentType][]string{parser.AgentOpenClaw: {root}},
		Machine:            "host",
		IDPrefix:           "host~",
		PathRewriter:       rewrite,
		StoredPathResolver: resolve,
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	const sessionID = "host~openclaw:main:remote-retain"
	storedPath := rewrite(parser.VirtualSourcePath(dbPath, "main:remote-retain"))
	assertMessageContent(t, database, sessionID, "hello", "old response")
	session, err := database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.FilePath)
	assert.Equal(t, storedPath, *session.FilePath)
	assert.Nil(t, session.SourceMissingAt)

	require.NoError(t, os.Remove(dbPath))
	stats = engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "fallback sync aborted: %+v", stats)

	messages, err := database.GetMessages(t.Context(), sessionID, 0, 100, true)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "hello", messages[0].Content)
	assert.Equal(t, "old response", messages[1].Content)
	session, err = database.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.FilePath)
	assert.Equal(t, storedPath, *session.FilePath)
	assert.Nil(t, session.SourceMissingAt)
}

func TestOpenClawSQLiteChangedPathArbitratesConfiguredRoots(t *testing.T) {
	firstRoot := t.TempDir()
	firstDB := syncenv.CreateOpenClawSyncSQLiteFixture(t, firstRoot, "duplicate")
	secondRoot := t.TempDir()
	secondDB := syncenv.CreateOpenClawSyncSQLiteFixture(t, secondRoot, "duplicate")
	syncenv.AddOpenClawSyncSQLiteSession(t, secondDB, "later-only")
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenClaw: {firstRoot, secondRoot},
		},
		Machine: "local",
	})
	t.Cleanup(engine.Close)

	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "initial sync aborted: %+v", stats)
	assertMessageContent(t, database, "openclaw:main:duplicate", "hello", "old response")
	assert.Equal(t,
		parser.VirtualSourcePath(firstDB, "main:duplicate"),
		database.GetSessionFilePath(t.Context(), "openclaw:main:duplicate"),
	)

	updateOpenClawSyncSQLiteFixture(t, secondDB, "later response")
	for _, suffix := range []string{"", "-wal", "-journal"} {
		t.Run("event "+suffix, func(t *testing.T) {
			require.NoError(t, engine.SyncPathsContext(
				t.Context(), []string{secondDB + suffix},
			))
			assertMessageContent(t, database, "openclaw:main:duplicate", "hello", "old response")
			assert.Equal(t,
				parser.VirtualSourcePath(firstDB, "main:duplicate"),
				database.GetSessionFilePath(t.Context(), "openclaw:main:duplicate"),
			)
			assertMessageContent(t, database, "openclaw:main:later-only", "hello", "later response")
			assert.Equal(t,
				parser.VirtualSourcePath(secondDB, "main:later-only"),
				database.GetSessionFilePath(t.Context(), "openclaw:main:later-only"),
			)
		})
	}

	deleteOpenClawSyncSQLiteSession(t, secondDB, "duplicate")
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{secondDB}))
	assertMessageContent(t, database, "openclaw:main:duplicate", "hello", "old response")
	assert.Equal(t,
		parser.VirtualSourcePath(firstDB, "main:duplicate"),
		database.GetSessionFilePath(t.Context(), "openclaw:main:duplicate"),
	)
	session, err := database.GetSessionFull(t.Context(), "openclaw:main:duplicate")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt)
}

func updateOpenClawSyncSQLiteFixture(t *testing.T, dbPath, content string) {
	t.Helper()
	database, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer database.Close()
	_, err = database.ExecContext(t.Context(), `
		UPDATE transcript_events
		SET event_json = REPLACE(event_json, 'old response', ?)
		WHERE event_json LIKE '%old response%'
	`, content)
	require.NoError(t, err)
}

func deleteOpenClawSyncSQLiteSession(t *testing.T, dbPath, sessionID string) {
	t.Helper()
	database, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = database.ExecContext(t.Context(),
		`DELETE FROM transcript_events WHERE session_id = ?`, sessionID,
	)
	require.NoError(t, err)
	require.NoError(t, database.Close())
}

func TestReconcileWatchRootsOpenCodeHybridPrefersCanonicalStorageSource(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	const sessionID = "hybrid-reconcile"
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	storagePath := storage.AddSession(
		t, "global", sessionID, "/workspace/storage", "Storage source",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(t, sessionID, "storage-message", "assistant", 1704067201000, nil)
	storage.AddTextPart(
		t, sessionID, "storage-message", "storage-part",
		"canonical storage content", 1704067201000,
	)

	sqlite := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	sqlite.AddProject(t, "project", "/workspace/sqlite")
	sqlite.AddSession(t, sessionID, "project", 1704067200000, 1704067209000)
	sqlite.AddMessage(t, "sqlite-message", sessionID, "assistant", 1704067201000)
	sqlite.AddTextPart(
		t, "sqlite-part", sessionID, "sqlite-message",
		"noncanonical sqlite content", 1704067201000,
	)

	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.OpencodeDir}, false,
	))

	assert.Equal(t, storagePath, env.DB.GetSessionFilePath(t.Context(), "opencode:"+sessionID))
	assertMessageContent(t, env.DB, "opencode:"+sessionID, "canonical storage content")
}

func TestReconcileWatchRootsOpenCodeHybridUnreadableSQLiteWithholdsTombstones(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	const priorID = "sqlite-prior"
	sqlite := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	sqlite.AddProject(t, "project", "/workspace/sqlite")
	sqlite.AddSession(t, priorID, "project", 1704067200000, 1704067209000)
	sqlite.AddMessage(t, "prior-message", priorID, "assistant", 1704067201000)
	sqlite.AddTextPart(
		t, "prior-part", priorID, "prior-message", "prior sqlite content",
		1704067201000,
	)
	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.OpencodeDir}, false,
	))
	assertMessageContent(t, env.DB, "opencode:"+priorID, "prior sqlite content")

	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	const storageID = "storage-partial"
	storagePath := storage.AddSession(
		t, "global", storageID, "/workspace/storage", "Storage partial",
		1704067210000, 1704067215000,
	)
	storage.AddMessage(t, storageID, "storage-message", "assistant", 1704067211000, nil)
	storage.AddTextPart(
		t, storageID, "storage-message", "storage-part", "partial storage content",
		1704067211000,
	)
	require.NoError(t, sqlite.DB.Close())
	require.NoError(t, os.WriteFile(sqlite.Path, []byte("not sqlite"), 0o600))

	err := env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.OpencodeDir}, false,
	)

	require.Error(t, err)
	var incomplete parser.DiscoveryIncompleteError
	require.ErrorAs(t, err, &incomplete)
	assert.Equal(t, parser.AgentOpenCode, incomplete.Provider)
	result := env.Engine.LastReconciliationResult()
	assert.False(t, result.Complete)
	assert.True(t, result.Aborted)
	assert.Positive(t, result.ProviderFailures)
	assert.Equal(t, storagePath, env.DB.GetSessionFilePath(t.Context(), "opencode:"+storageID),
		"storage candidates yielded before the SQLite failure must still commit")
	assertMessageContent(t, env.DB, "opencode:"+storageID, "partial storage content")
	prior, getErr := env.DB.GetSessionFull(t.Context(), "opencode:"+priorID)
	require.NoError(t, getErr)
	require.NotNil(t, prior)
	assert.Nil(t, prior.DeletionCause,
		"incomplete SQLite discovery must withhold tombstone authority")
	var retry interface {
		error
		ReconciliationRetryRoots() []string
	}
	require.ErrorAs(t, err, &retry)
	assert.Equal(t, []string{env.OpencodeDir}, retry.ReconciliationRetryRoots())

	require.NoError(t, os.Remove(sqlite.Path))
	restored := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	restored.AddProject(t, "project", "/workspace/sqlite")
	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.OpencodeDir}, false,
	))
	prior, getErr = env.DB.GetSessionFull(t.Context(), "opencode:"+priorID)
	require.NoError(t, getErr)
	syncfixture.AssertSourceMissingState(t, prior)
}

func TestReconcileWatchRootsOpenCodeHybridCardinalityAndIdleGate(t *testing.T) {
	const rows = 40
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	shadowPath := storage.AddSession(
		t, "global", "hybrid-0000", "/workspace/storage", "Storage shadow",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(t, "hybrid-0000", "storage-message", "assistant", 1704067201000, nil)
	storage.AddTextPart(
		t, "hybrid-0000", "storage-message", "storage-part",
		"canonical storage content", 1704067201000,
	)
	sqlite := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	sqlite.AddProject(t, "project", "/workspace/sqlite")
	for i := range rows {
		sessionID := fmt.Sprintf("hybrid-%04d", i)
		messageID := fmt.Sprintf("message-%04d", i)
		partID := fmt.Sprintf("part-%04d", i)
		updated := int64(1704067209000)
		if i == 0 {
			updated = time.Now().Add(time.Hour).UnixMilli()
		}
		sqlite.AddSession(t, sessionID, "project", 1704067200000, updated)
		sqlite.AddMessage(t, messageID, sessionID, "assistant", 1704067201000)
		sqlite.AddTextPart(t, partID, sessionID, messageID,
			"sqlite content "+sessionID, 1704067201000)
	}

	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.OpencodeDir}, false,
	))
	first := env.Engine.LastReconciliationResult()
	assert.True(t, first.Complete)
	assert.Equal(t, rows-1, first.Metrics.OpenCodeSQLiteParses,
		"the storage-shadowed row must not be parsed from SQLite")
	assert.Equal(t, shadowPath, env.DB.GetSessionFilePath(t.Context(), "opencode:hybrid-0000"))
	assertMessageContent(t, env.DB, "opencode:hybrid-0000", "canonical storage content")

	scans := opencode.OpenCodeContainerChildScans()
	lookups := opencode.OpenCodeSessionChildLookups()
	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{env.OpencodeDir}, false,
	))
	assert.Zero(t, opencode.OpenCodeContainerChildScans()-scans)
	assert.Zero(t, opencode.OpenCodeSessionChildLookups()-lookups)
	idle := env.Engine.LastReconciliationResult()
	assert.True(t, idle.Complete)
	assert.Zero(t, idle.Metrics.OpenCodeSQLiteParses,
		"an unchanged trusted shared container must gate every row before parse")
	assert.LessOrEqual(t, idle.Metrics.MaxSpoolPageRows, sync.PageSizeForTest)
}

func TestReconcileWatchRootsScopesDiscoveryToRequestedRoot(t *testing.T) {
	t.Parallel()
	requested := t.TempDir()
	unrelated := t.TempDir()
	env := syncenv.Setup(t, WithClaudeDirs([]string{requested, unrelated}))
	content := testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, "scoped").String()
	env.WriteSession(t, requested, filepath.Join("project", "requested.jsonl"), content)
	env.WriteSession(t, unrelated, filepath.Join("project", "unrelated.jsonl"), content)

	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{requested}, false,
	))

	requestedSession, err := env.DB.GetSession(t.Context(), "requested")
	require.NoError(t, err)
	assert.NotNil(t, requestedSession)
	unrelatedSession, err := env.DB.GetSession(t.Context(), "unrelated")
	require.NoError(t, err)
	assert.Nil(t, unrelatedSession)
}

func TestReconcileWatchRootsBoundsDiscoveryPagesAcrossArchiveCardinality(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		count              int
		wantMaxPage        int
		wantProviderBuffer int
	}{
		{count: 3, wantMaxPage: 3, wantProviderBuffer: 3},
		{count: 80, wantMaxPage: sync.PageSizeForTest, wantProviderBuffer: 64},
	} {
		t.Run(fmt.Sprintf("sessions-%d", tc.count), func(t *testing.T) {
			t.Parallel()
			env := syncenv.SetupAgent(t, parser.AgentClaude)
			content := testjsonl.NewSessionBuilder().
				AddClaudeUser(syncenv.TsEarly, "bounded reconciliation").
				String()
			for i := range tc.count {
				env.WriteClaudeSession(
					t, "project", fmt.Sprintf("bounded-%04d.jsonl", i), content,
				)
			}

			require.NoError(t, env.Engine.ReconcileWatchRoots(
				t.Context(), []string{env.ClaudeDir}, false,
			))

			result := env.Engine.LastReconciliationResult()
			assert.True(t, result.Complete)
			assert.False(t, result.Aborted)
			assert.Equal(t, tc.wantMaxPage, result.Metrics.MaxSpoolPageRows)
			assert.Equal(t, tc.wantMaxPage, result.Metrics.MaxRehydratedSources)
			assert.Equal(t, tc.wantProviderBuffer, result.Metrics.MaxProviderBuffered)
			// Up to 8 senders, 16 buffered results, and one received result
			// awaiting the collector's metric decrement can be counted at once.
			assert.LessOrEqual(t, result.Metrics.MaxWorkerResults, 25)
			assert.LessOrEqual(t, result.Metrics.MaxPendingWrites, 100)
			assert.Positive(t, result.Metrics.MaxWorkerResults)
			assert.Positive(t, result.Metrics.MaxPendingWrites)
			assert.Equal(t, 1, result.Metrics.GlobalLinkPasses,
				"global subagent linking must run once after every reconciliation page")
			stored, err := env.DB.GetSession(t.Context(), "bounded-0000")
			require.NoError(t, err)
			assert.NotNil(t, stored)
		})
	}
}

func TestColdArchiveChangedPathAndReconciliationAreCardinalityBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	type outcome struct {
		appendStats      sync.SyncStats
		replacementStats sync.SyncStats
		deleted          bool
		oldRenamePrefix  bool
		newRenamePrefix  bool
	}
	var outcomes []outcome
	for _, tc := range []struct {
		name      string
		coldFiles int
	}{
		{name: "small", coldFiles: 3},
		{name: "large", coldFiles: 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := syncenv.SetupAgent(t, parser.AgentClaude)
			changed := testjsonl.NewSessionBuilder().
				AddClaudeUser(syncenv.TsEarly, "changed session").
				String()
			changedPath := env.WriteClaudeSession(
				t, "active", "changed-session.jsonl", changed,
			)
			cold := testjsonl.NewSessionBuilder().
				AddClaudeUser(syncenv.TsEarly, "cold session").
				String()
			for i := range tc.coldFiles {
				env.WriteClaudeSession(
					t,
					fmt.Sprintf("cold-%03d", i),
					fmt.Sprintf("cold-%03d.jsonl", i),
					cold,
				)
			}

			env.Engine.SyncPathsContext(t.Context(), []string{changedPath})
			stored, err := env.DB.GetSession(t.Context(), "changed-session")
			require.NoError(t, err)
			require.NotNil(t, stored)
			coldStored, err := env.DB.GetSession(t.Context(), "cold-000")
			require.NoError(t, err)
			assert.Nil(t, coldStored,
				"changed-path sync must not classify an unchanged cold archive")

			appendFile, err := os.OpenFile(changedPath, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = appendFile.WriteString(testjsonl.NewSessionBuilder().
				AddClaudeAssistant(syncenv.TsEarlyS5, "appended answer").
				String())
			require.NoError(t, err)
			require.NoError(t, appendFile.Close())
			env.Engine.SyncPathsContext(t.Context(), []string{changedPath})
			appendStats := env.Engine.LastSyncStats()
			assert.Equal(t, 1, appendStats.TotalSessions)
			assert.Equal(t, 1, appendStats.Synced)
			syncenv.AssertSessionMessageCount(t, env.DB, "changed-session", 2)

			replacement := testjsonl.NewSessionBuilder().
				AddClaudeUser(syncenv.TsEarly, "atomic replacement").
				AddClaudeAssistant(syncenv.TsEarlyS5, "replacement answer").
				String()
			temp, err := os.CreateTemp(filepath.Dir(changedPath), ".replacement-*")
			require.NoError(t, err)
			_, err = temp.WriteString(replacement)
			require.NoError(t, err)
			require.NoError(t, temp.Close())
			require.NoError(t, os.Rename(temp.Name(), changedPath))
			env.Engine.SyncPathsContext(t.Context(), []string{changedPath})
			replacementStats := env.Engine.LastSyncStats()
			assert.Equal(t, 1, replacementStats.TotalSessions)
			assert.Equal(t, 1, replacementStats.Synced)
			assertMessageContent(
				t, env.DB, "changed-session", "atomic replacement", "replacement answer",
			)

			moveContent := testjsonl.NewSessionBuilder().
				AddClaudeUser(syncenv.TsEarly, "directory rename").
				String()
			oldDir := filepath.Join(env.ClaudeDir, "rename-source")
			oldPath := env.WriteSession(t, oldDir, "directory-move.jsonl", moveContent)
			env.Engine.SyncPathsContext(t.Context(), []string{oldPath})
			newDir := filepath.Join(env.ClaudeDir, "rename-destination")
			require.NoError(t, os.Rename(oldDir, newDir))

			require.NoError(t, env.Engine.ReconcileWatchRoots(
				t.Context(), []string{env.ClaudeDir}, false,
			))
			result := env.Engine.LastReconciliationResult()
			assert.True(t, result.Complete)
			assert.False(t, result.Aborted)
			assert.LessOrEqual(t, result.Metrics.MaxSpoolPageRows, sync.PageSizeForTest)
			assert.LessOrEqual(t, result.Metrics.MaxProviderBuffered, 64)
			assert.LessOrEqual(t, result.Metrics.MaxRehydratedSources, sync.PageSizeForTest)
			// Up to 8 senders, 16 buffered results, and one received result
			// awaiting the collector's metric decrement can be counted at once.
			assert.LessOrEqual(t, result.Metrics.MaxWorkerResults, 25)
			assert.LessOrEqual(t, result.Metrics.MaxPendingWrites, 100)
			assert.Equal(t, 1, result.Metrics.GlobalLinkPasses)
			assert.Equal(t, filepath.Join(newDir, "directory-move.jsonl"),
				env.DB.GetSessionFilePath(t.Context(), "directory-move"),
			)
			oldRenamePrefix, err := env.DB.HasActiveSessionSourceBelow(t.Context(),
				string(parser.AgentClaude), oldDir,
			)
			require.NoError(t, err)
			newRenamePrefix, err := env.DB.HasActiveSessionSourceBelow(t.Context(),
				string(parser.AgentClaude), newDir,
			)
			require.NoError(t, err)
			assert.False(t, oldRenamePrefix,
				"one reconciliation must retire source-side ownership after a directory rename")
			assert.True(t, newRenamePrefix,
				"one reconciliation must activate destination ownership after a directory rename")

			require.NoError(t, os.Remove(changedPath))
			require.NoError(t, env.Engine.ReconcileWatchRoots(
				t.Context(), []string{env.ClaudeDir}, false,
			))
			deletedSession, err := env.DB.GetSession(t.Context(), "changed-session")
			require.NoError(t, err)
			require.NotNil(t, deletedSession)
			full, err := env.DB.GetSessionFull(t.Context(), "changed-session")
			require.NoError(t, err)
			syncfixture.AssertSourceMissingState(t, full)
			deleted := full.SourceMissingAt != nil
			assert.True(t, deleted,
				"authoritative reconciliation must tombstone the deleted source")

			outcomes = append(outcomes, outcome{
				appendStats: appendStats, replacementStats: replacementStats,
				deleted: deleted, oldRenamePrefix: oldRenamePrefix,
				newRenamePrefix: newRenamePrefix,
			})
		})
	}
	require.Len(t, outcomes, 2)
	assert.Equal(t, outcomes[0], outcomes[1],
		"changed-path classification, deletion, and rename ownership must not scale with cold cardinality")
}

func TestReconcileWatchRootsPreservesSessionWhenPersistentBackingDatabaseDisappears(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dbPath := createShelleyMainDB(t, dir)
	engine, database := newShelleyEngine(t, dir)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.Remove(dbPath))

	require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{dir}, false))

	stored, err := database.GetSession(t.Context(), "shelley:cMAIN1")
	require.NoError(t, err)
	require.NotNil(t, stored,
		"a vanished backing database must not erase the persistent SQLite archive")
	assert.Equal(t, "shelley:cMAIN1", stored.ID)
}

func TestReconcileWatchRootsKiroPreservesOnlySQLiteSourcesWithHashPaths(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "kiro#archive")
	require.NoError(t, os.Mkdir(root, 0o700))
	env := syncenv.SetupAgentDirs(t, parser.AgentKiro, []string{root})
	ks := syncenv.CreateKiroSQLiteDB(t, root)
	ks.AddSession(
		t, "/home/user/code/kiro-app", "sqlite-session",
		syncenv.ReadKiroSQLiteFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)
	ks.Close(t)
	const legacyID = "legacy#session"
	writeLegacyKiroSession(t, root, legacyID, "legacy should be tombstoned")

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	require.Equal(t, 2, stats.Synced)
	require.NoError(t, os.Remove(ks.Path))
	require.NoError(t, os.Remove(filepath.Join(root, legacyID+".jsonl")))
	require.NoError(t, os.Remove(filepath.Join(root, legacyID+".json")))

	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{root}, false,
	))

	sqliteSession, err := env.DB.GetSession(t.Context(), "kiro:sqlite-session")
	require.NoError(t, err)
	assert.NotNil(t, sqliteSession,
		"a vanished Kiro SQLite store must preserve its archived members")
	legacySession, err := env.DB.GetSession(t.Context(), "kiro:"+legacyID)
	require.NoError(t, err)
	assert.NotNil(t, legacySession,
		"an ordinary Kiro JSONL source must tombstone even when its root and filename contain #")
}

func TestReconcileWatchRootsKiroSQLiteBasenameJSONLRemainsLegacy(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env := syncenv.SetupAgentDirs(t, parser.AgentKiro, []string{root})
	ks := syncenv.CreateKiroSQLiteDB(t, root)
	ks.AddSession(
		t, "/home/user/code/kiro-app", "sqlite-session",
		syncenv.ReadKiroSQLiteFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)
	ks.Close(t)
	legacyIDs := []string{
		"data.sqlite3#legacy",
		"data.sqlite3-copy#legacy",
		"data.sqlite3-wal#legacy",
		"data.sqlite30#legacy",
		"other.sqlite3#legacy",
	}
	for _, id := range legacyIDs {
		writeLegacyKiroSession(t, root, id, "legacy basename collision")
	}

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	require.Equal(t, 6, stats.Synced)
	for _, id := range legacyIDs {
		stored, err := env.DB.GetSession(t.Context(), "kiro:"+id)
		require.NoError(t, err)
		require.NotNil(t, stored, "legacy source %s must sync as JSONL", id)
	}

	require.NoError(t, os.Remove(ks.Path))
	for _, id := range legacyIDs {
		require.NoError(t, os.Remove(filepath.Join(root, id+".jsonl")))
		require.NoError(t, os.Remove(filepath.Join(root, id+".json")))
	}
	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{root}, false,
	))

	sqliteSession, err := env.DB.GetSession(t.Context(), "kiro:sqlite-session")
	require.NoError(t, err)
	assert.NotNil(t, sqliteSession,
		"the real Kiro SQLite member must survive a vanished container")
	for _, id := range legacyIDs {
		stored, err := env.DB.GetSession(t.Context(), "kiro:"+id)
		require.NoError(t, err)
		assert.NotNil(t, stored, "deleted legacy source %s remains browsable", id)
	}
}

func TestOrdinarySyncPreservesPersistentArchiveAfterSourceDeletion(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	content := testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, "archived").String()
	path := env.WriteClaudeSession(t, "archive-project", "persistent-archive.jsonl", content)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.Remove(path))

	env.Engine.SyncAll(t.Context(), nil)

	active, err := env.DB.GetSession(t.Context(), "persistent-archive")
	require.NoError(t, err)
	assert.NotNil(t, active,
		"ordinary sync preserves the archive; only watcher reconciliation tombstones")
}

func TestWatcherPathDeletionTombstonesPersistentArchiveSource(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	content := testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, "archived").String()
	path := env.WriteClaudeSession(t, "archive-project", "watcher-delete.jsonl", content)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.Remove(path))

	env.Engine.SyncPathsContext(t.Context(), []string{path})

	active, err := env.DB.GetSession(t.Context(), "watcher-delete")
	require.NoError(t, err)
	assert.NotNil(t, active, "watcher deletion must preserve the missing source")
	archived, err := env.DB.GetSessionFull(t.Context(), "watcher-delete")
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, archived)
}

func writeLinkedWorktree(t *testing.T, mainRepo, worktree, name string) {
	t.Helper()
	gitDir := filepath.Join(mainRepo, ".git", "worktrees", name)
	dbtest.WriteTestFile(t, filepath.Join(worktree, ".git"), []byte("gitdir: "+gitDir+"\n"))
	dbtest.WriteTestFile(t, filepath.Join(gitDir, "commondir"), []byte("../..\n"))
}

func TestSyncEngineWorktreesShareProject(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	root := t.TempDir()
	mainRepo := filepath.Join(root, "agentsview")
	worktree := filepath.Join(root, "agentsview-worktree-tool-call-arguments")
	writeLinkedWorktree(t, mainRepo, worktree, "feature")

	mainContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Main repo", mainRepo).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	worktreeContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Worktree", worktree).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	env.WriteClaudeSessionForProject(
		t, "/Users/me/code/agentsview",
		"main-repo.jsonl", mainContent,
	)
	env.WriteClaudeSessionForProject(
		t, "/Users/me/code/agentsview-worktree-tool-call-arguments",
		"worktree-repo.jsonl", worktreeContent,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2 + 0, Synced: 2, Skipped: 0})

	assertSessionProject(t, env.DB, "main-repo", "agentsview")
	assertSessionProject(t, env.DB, "worktree-repo", "agentsview")

	projects, err := env.DB.GetProjects(t.Context(), false, false)
	require.NoError(t, err, "GetProjects")
	require.Len(t, projects, 1, "len(projects) = %d, want 1", len(projects))
	require.Equal(t, "agentsview", projects[0].Name, "project name = %q, want %q", projects[0].Name, "agentsview")
	require.Equal(t, 2, projects[0].SessionCount, "session_count = %d, want 2", projects[0].SessionCount)
}

func TestSyncEngineWorktreeProjectWhenPathMissing(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	mainContent := testjsonl.NewSessionBuilder().
		AddRaw(`{"type":"user","timestamp":"2024-01-01T10:00:00Z","cwd":"/workspace/agentsview","gitBranch":"main","message":{"content":"hello"}}`).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	worktreeContent := testjsonl.NewSessionBuilder().
		AddRaw(`{"type":"user","timestamp":"2024-01-01T10:00:00Z","cwd":"/workspace/agentsview-worktree-tool-call-arguments","gitBranch":"worktree-tool-call-arguments","message":{"content":"hello"}}`).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	env.WriteClaudeSessionForProject(
		t, "/Users/me/code/agentsview",
		"offline-main.jsonl", mainContent,
	)
	env.WriteClaudeSessionForProject(
		t, "/Users/me/code/agentsview-worktree-tool-call-arguments",
		"offline-worktree.jsonl", worktreeContent,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2 + 0, Synced: 2, Skipped: 0})

	assertSessionProject(t, env.DB, "offline-main", "agentsview")
	assertSessionProject(t, env.DB, "offline-worktree", "agentsview")
}

func TestRemoteGitHubWorktreeProjectWhenPathMissing(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	sessionCwd := filepath.Join(
		t.TempDir(), "missing", "worktrees", "github.com", "example-org",
		"sample-service", "fix-123", "cmd", "server",
	)
	require.NoDirExists(t, sessionCwd, "fixture cwd must remain unavailable locally")

	content := testjsonl.NewSessionBuilder().
		AddRaw(fmt.Sprintf(`{"type":"user","timestamp":"2024-01-01T10:00:00Z","cwd":%q,"gitBranch":"fix-123","message":{"content":"hello"}}`, sessionCwd)).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	env.WriteClaudeSessionForProject(
		t, "/remote/sessions/sample-service",
		"remote-github-worktree.jsonl", content,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1, Skipped: 0})

	assertSessionProject(t, env.DB, "remote-github-worktree", "sample_service")
}

func TestSyncEngineMappingPreservesParserProjectIdentitySnapshot(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	assert.Equal(t, "local", env.Engine.Machine())

	root := t.TempDir()
	worktreePrefix := filepath.Join(root, "my-app.worktrees")
	sessionCwd := filepath.Join(worktreePrefix, "feature-login")
	_, err := env.DB.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: worktreePrefix,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Worktree mapped", sessionCwd).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	env.WriteClaudeSessionForProject(
		t, sessionCwd,
		"mapped-worktree.jsonl", content,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	assertSessionProject(
		t, env.DB, "mapped-worktree", "canonical_app",
	)

	observations, err := env.DB.ListProjectIdentityObservations(
		t.Context(), []string{"canonical_app"},
	)
	require.NoError(t, err, "ListProjectIdentityObservations")
	require.Len(t, observations, 1)
	assert.Equal(t, "canonical_app", observations[0].Project)
	assert.Equal(t, sessionCwd, observations[0].RootPath)

	snapshots, err := env.DB.ListSessionProjectIdentitySnapshots(
		t.Context(),
	)
	require.NoError(t, err, "ListSessionProjectIdentitySnapshots")
	require.Len(t, snapshots, 1)
	assert.Equal(t, "mapped-worktree", snapshots[0].SessionID)
	assert.Equal(t, "feature_login", snapshots[0].Project)
	assert.Equal(t, sessionCwd, snapshots[0].RootPath)
}

func TestResyncPreservesPendingClaudeFastPricingForOrphan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	content := testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, "hello", "/project").String()
	file := env.WriteClaudeSession(t, "project", "expired.jsonl", content)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1})
	require.NoError(t, env.DB.ReplaceSessionMessages(ctx, "expired", []db.Message{{
		SessionID: "expired", Role: "assistant", Content: "reply", TokenUsage: []byte(`{"speed":"fast","input_tokens":100}`),
	}}))
	require.NoError(t, env.DB.Update(ctx, func(tx *sql.Tx) error { return db.WriteUserVersion(ctx, tx, 273) }))
	path := env.DB.Path()
	env.Engine.Close()
	require.NoError(t, env.DB.Close())
	require.NoError(t, os.Remove(file))
	env.WriteClaudeSession(t, "project", "live.jsonl", content)

	archive, err := archivedb.Wrap(db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, archive.Close()) })
	engine := sync.NewEngine(ctx, archive, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {env.ClaudeDir}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	stats := engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "warnings: %v", stats.Warnings)
	require.Equal(t, 1, stats.OrphanedCopied)
	require.NoError(t, archive.RunDeferredMaintenance(ctx))
	rows, err := archive.GetAllMessages(ctx, "expired")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "anthropic-fast", rows[0].ProviderID)
}

func TestResyncKeepsMissingFolderProjectWhenSiblingRepoDisappears(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	root := t.TempDir()
	cwd := filepath.Join(root, "scratch-notes")
	billing := filepath.Join(root, "billing-service")
	require.NoError(t, os.MkdirAll(filepath.Join(billing, ".git"), 0o755))
	writeLinkedWorktree(t, filepath.Join(root, "alpha"), filepath.Join(root, "alpha-feat"), "feat")

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "take notes", cwd).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	env.WriteClaudeSessionForProject(t, cwd, "notes.jsonl", content)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1})
	assertSessionProject(t, env.DB, "notes", "scratch_notes")

	require.NoError(t, os.RemoveAll(billing))
	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "ResyncAll aborted: %v", stats.Warnings)
	assertSessionProject(t, env.DB, "notes", "scratch_notes")
}

func TestDeletedLinkedWorktreeProjectSurvivesReparseAndResync(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, remote string }{
		{"with remote", "https://github.com/example/asset-library.git"},
		{"without remote", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			testDeletedLinkedWorktreeProject(t, tc.remote)
		})
	}
}

func testDeletedLinkedWorktreeProject(t *testing.T, remote string) {
	t.Helper()
	env := syncenv.SetupAgent(t, parser.AgentCodex)
	ctx := t.Context()

	root := t.TempDir()
	mainRoot := filepath.Join(root, "code", "asset-library")
	worktreeRoot := filepath.Join(
		root, "tmp", "asset-library-docs-assets-upload",
	)
	worktreeGitDir := filepath.Join(
		mainRoot, ".git", "worktrees", "docs-assets-upload",
	)
	require.NoError(t, os.MkdirAll(worktreeGitDir, 0o755))
	require.NoError(t, os.MkdirAll(worktreeRoot, 0o755))
	dbtest.WriteTestFile(
		t,
		filepath.Join(worktreeRoot, ".git"),
		[]byte("gitdir: "+worktreeGitDir+"\n"),
	)
	dbtest.WriteTestFile(
		t,
		filepath.Join(worktreeGitDir, "commondir"),
		[]byte("../..\n"),
	)
	config := "[core]\n\tbare = false\n"
	if remote != "" {
		config += "[remote \"origin\"]\n\turl = " + remote + "\n"
	}
	dbtest.WriteTestFile(t, filepath.Join(mainRoot, ".git", "config"), []byte(config))

	const sessionUUID = "019faa49-a61a-7282-8376-12dd025a5f0c"
	initial := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, sessionUUID, worktreeRoot, "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "upload the asset").
		String()
	env.WriteCodexSession(
		t,
		filepath.Join("2026", "07", "28"),
		"rollout-2026-07-28T14-53-01-"+sessionUUID+".jsonl",
		initial,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	sessionID := "codex:" + sessionUUID
	assertSessionProject(t, env.DB, sessionID, "asset_library")
	initialSnapshots, err := env.DB.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, initialSnapshots, 1)
	assert.Equal(t, "asset_library", initialSnapshots[0].Project)
	assert.Equal(t, remote, initialSnapshots[0].GitRemote)
	assert.Equal(t, export.WorktreeLinked, initialSnapshots[0].WorktreeRelationship)

	require.NoError(t, os.RemoveAll(worktreeRoot))
	require.NoDirExists(t, worktreeRoot)

	updated := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, sessionUUID, worktreeRoot, "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "upload the asset").
		AddCodexMessage(syncenv.TsEarlyS5, "assistant", "uploaded").
		String()
	env.WriteCodexSession(
		t,
		filepath.Join("2026", "07", "28"),
		"rollout-2026-07-28T14-53-01-"+sessionUUID+".jsonl",
		updated,
	)

	require.NoError(t, env.Engine.SyncSingleSession(sessionID))
	assertSessionProject(t, env.DB, sessionID, "asset_library")

	snapshots, err := env.DB.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, "asset_library", snapshots[0].Project)
	assert.Equal(t, remote, snapshots[0].GitRemote)

	// A previous rebuild may have replaced the project with the folder name.
	require.NoError(t, env.DB.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE sessions SET project = ? WHERE id = ?", "asset_library_docs_assets_upload", sessionID)
		return err
	}))

	stats := env.Engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "ResyncAll aborted: %v", stats.Warnings)
	assertSessionProject(t, env.DB, sessionID, "asset_library")

	snapshots, err = env.DB.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.Equal(t, "asset_library", snapshots[0].Project)
}

func TestResyncAllUpgradeKeepsFreshProjectSnapshotAndDropsLegacyOrphan(
	t *testing.T,
) {
	t.Parallel()
	const (
		legacyDataVersion = 67
		liveSessionID     = "mapped-worktree-upgrade"
		orphanSessionID   = "mapped-orphan-upgrade"
		targetProject     = "canonical_app"
		sourceProject     = "feature_login"
	)
	ctx := t.Context()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	root := t.TempDir()
	worktreePrefix := filepath.Join(root, "my-app.worktrees")
	sessionCwd := filepath.Join(worktreePrefix, "feature-login")
	_, err := env.DB.CreateWorktreeProjectMapping(
		ctx,
		db.WorktreeProjectMapping{
			Machine: "local", PathPrefix: worktreePrefix,
			Project: targetProject, Enabled: true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Upgrade mapped worktree", sessionCwd).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	env.WriteClaudeSessionForProject(
		t, sessionCwd, liveSessionID+".jsonl", content,
	)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	require.NoError(t, env.DB.UpsertSessionWithProjectIdentity(ctx,
		db.Session{
			ID: orphanSessionID, Project: targetProject,
			Machine: "local", Agent: "claude", Cwd: "/archived/worktree",
		},
		export.ProjectIdentityObservation{
			SessionID: orphanSessionID, Project: targetProject,
			Machine: "local", RootPath: "/archived/worktree",
		},
		targetProject,
	))

	dbPath := env.DB.Path()
	require.NoError(t, env.DB.CloseConnections(ctx), "CloseConnections")
	raw, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open legacy archive")
	require.Less(t, legacyDataVersion, db.CurrentDataVersion(),
		"fixture must predate the current data version to trigger an upgrade")
	_, err = raw.ExecContext(ctx, fmt.Sprintf(`
		UPDATE session_project_identity_snapshots
		SET project = ?
		WHERE session_id = ?;
		PRAGMA user_version = %d`, legacyDataVersion),
		targetProject, liveSessionID,
	)
	require.NoError(t, err, "simulate legacy mapped snapshots")
	require.NoError(t, raw.Close(), "close legacy archive")
	require.NoError(t, env.DB.Reopen(), "Reopen")

	before, err := env.DB.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err, "list legacy snapshots")
	require.Len(t, before, 2)
	for _, snapshot := range before {
		assert.Equal(t, targetProject, snapshot.Project,
			"fixture must represent target-labelled legacy evidence")
	}

	stats := env.Engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "ResyncAll aborted: %v", stats.Warnings)
	require.Equal(t, 1, stats.Synced)
	require.Equal(t, 1, stats.OrphanedCopied)
	assertSessionProject(t, env.DB, liveSessionID, targetProject)
	assertSessionProject(t, env.DB, orphanSessionID, targetProject)

	after, err := env.DB.ListSessionProjectIdentitySnapshots(ctx)
	require.NoError(t, err, "list upgraded snapshots")
	require.Len(t, after, 1,
		"unreconstructable orphan evidence must be discarded")
	assert.Equal(t, liveSessionID, after[0].SessionID)
	assert.Equal(t, sourceProject, after[0].Project,
		"metadata copy must retain the freshly parsed source label")
}

func TestSyncSingleSessionAppliesWorktreeProjectMapping(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	root := t.TempDir()
	worktreePrefix := filepath.Join(root, "my-app.worktrees")
	sessionCwd := filepath.Join(worktreePrefix, "feature-login")
	_, err := env.DB.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: worktreePrefix,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Worktree mapped single", sessionCwd).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	env.WriteClaudeSessionForProject(
		t, sessionCwd,
		"mapped-worktree-single.jsonl", content,
	)

	err = env.Engine.SyncSingleSession(
		"mapped-worktree-single",
	)
	require.NoError(t, err, "SyncSingleSession")

	assertSessionProject(
		t, env.DB, "mapped-worktree-single", "canonical_app",
	)
}

func TestSyncSingleSessionSkippedClaudeDoesNotApplyWorktreeProjectMapping(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	root := t.TempDir()
	worktreePrefix := filepath.Join(root, "my-app.worktrees")
	sessionCwd := filepath.Join(worktreePrefix, "feature-login")
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Worktree mapped after initial sync", sessionCwd).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	env.WriteClaudeSessionForProject(
		t, sessionCwd,
		"mapped-worktree-single-skip.jsonl", content,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	before, err := env.DB.GetSession(
		t.Context(), "mapped-worktree-single-skip",
	)
	require.NoError(t, err, "GetSession before mapping")
	require.NotNil(t, before, "session missing before mapping")
	require.NotEqual(t, "canonical_app", before.Project, "project before mapping = %q, want stale project", before.Project)
	require.Nil(t, before.LocalModifiedAt, "local_modified_at before mapping = %v, want nil", before.LocalModifiedAt)

	_, err = env.DB.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: worktreePrefix,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	err = env.Engine.SyncSingleSession(
		"mapped-worktree-single-skip",
	)
	require.NoError(t, err, "SyncSingleSession")

	after, err := env.DB.GetSession(
		t.Context(), "mapped-worktree-single-skip",
	)
	require.NoError(t, err, "GetSession after skipped sync")
	require.NotNil(t, after, "session missing after skipped sync")
	require.Equal(t, before.Project, after.Project, "project after skipped sync = %q, want %q", after.Project, before.Project)
}

func TestSyncAllSkippedClaudeDoesNotApplyWorktreeProjectMapping(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	root := t.TempDir()
	worktreePrefix := filepath.Join(root, "my-app.worktrees")
	sessionCwd := filepath.Join(worktreePrefix, "feature-login")
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Worktree mapped during normal skip", sessionCwd).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	env.WriteClaudeSessionForProject(
		t, sessionCwd,
		"mapped-worktree-syncall-skip.jsonl", content,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	before, err := env.DB.GetSession(
		t.Context(), "mapped-worktree-syncall-skip",
	)
	require.NoError(t, err, "GetSession before mapping")
	require.NotNil(t, before, "session missing before mapping")
	require.NotEqual(t, "canonical_app", before.Project, "project before mapping = %q, want stale project", before.Project)
	_, err = env.DB.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: worktreePrefix,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        0,
		Skipped:       1,
	})

	after, err := env.DB.GetSession(
		t.Context(), "mapped-worktree-syncall-skip",
	)
	require.NoError(t, err, "GetSession after skipped sync")
	require.NotNil(t, after, "session missing after skipped sync")
	require.Equal(t, before.Project, after.Project, "project after skipped sync = %q, want %q", after.Project, before.Project)
}

func TestSyncPathsSkippedClaudeDoesNotApplyWorktreeProjectMapping(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	root := t.TempDir()
	worktreePrefix := filepath.Join(root, "my-app.worktrees")
	sessionCwd := filepath.Join(worktreePrefix, "feature-login")
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Worktree mapped during path skip", sessionCwd).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	path := env.WriteClaudeSessionForProject(
		t, sessionCwd,
		"mapped-worktree-syncpaths-skip.jsonl", content,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	before, err := env.DB.GetSession(
		t.Context(), "mapped-worktree-syncpaths-skip",
	)
	require.NoError(t, err, "GetSession before mapping")
	require.NotNil(t, before, "session missing before mapping")
	require.NotEqual(t, "canonical_app", before.Project, "project before mapping = %q, want stale project", before.Project)
	beforeFull, err := env.DB.GetSessionFull(
		t.Context(), "mapped-worktree-syncpaths-skip",
	)
	require.NoError(t, err, "GetSessionFull before mapping")

	_, err = env.DB.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: worktreePrefix,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	env.Engine.SyncPaths([]string{path})

	after, err := env.DB.GetSessionFull(
		t.Context(),
		"mapped-worktree-syncpaths-skip",
	)
	require.NoError(t, err, "GetSessionFull after skipped path sync")
	require.Equal(t, beforeFull.Project, after.Project, "project after skipped path sync = %q, want %q", after.Project, beforeFull.Project)
	require.Equal(t, testStringPtrValue(beforeFull.LocalModifiedAt),
		testStringPtrValue(after.LocalModifiedAt),
		"local_modified_at after skipped path sync = %v, want %v",
		after.LocalModifiedAt,
		beforeFull.LocalModifiedAt,
	)
}

func TestRunExclusiveSerializesWorktreeReclassification(t *testing.T) {
	t.Parallel()
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	ctx := t.Context()
	require.NoError(t, database.UpsertSession(ctx, db.Session{
		ID: "session", Machine: "archive.example", Agent: "claude",
		Project: "branch", Cwd: "/worktrees/service/branch",
	}))
	draft := projectdb.WorktreeReclassificationDraft{
		Machine: "archive.example", PathPrefix: "/worktrees/service",
		Project: "service", Enabled: true,
	}
	preview, err := database.PreviewWorktreeReclassification(ctx, draft)
	require.NoError(t, err)
	engine := sync.NewEngine(ctx, database, sync.EngineConfig{Machine: "archive.example"})

	entered := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- engine.RunExclusive(func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	applyAttempted := make(chan struct{})
	applyDone := make(chan error, 1)
	go func() {
		close(applyAttempted)
		_, _, applyErr := engine.ApplyWorktreeReclassification(
			ctx, draft, preview.MappingToken, preview.ExistingMappingID,
		)
		applyDone <- applyErr
	}()
	<-applyAttempted
	select {
	case applyErr := <-applyDone:
		require.Failf(t, "apply overlapped exclusive work", "error: %v", applyErr)
	case <-time.After(25 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the held exclusive work keeps the apply waiting
	}
	close(release)
	require.NoError(t, <-firstDone)
	require.NoError(t, <-applyDone)

	session, err := database.GetSession(ctx, "session")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "service", session.Project)
}

func TestSyncSingleSessionIncrementalAppliesWorktreeProjectMapping(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	root := t.TempDir()
	worktreePrefix := filepath.Join(root, "my-app.worktrees")
	sessionCwd := filepath.Join(worktreePrefix, "feature-login")
	initial := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Worktree mapped after append", sessionCwd).
		String()

	path := env.WriteClaudeSessionForProject(
		t, sessionCwd,
		"mapped-worktree-single-incremental.jsonl", initial,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	before, err := env.DB.GetSession(
		t.Context(), "mapped-worktree-single-incremental",
	)
	require.NoError(t, err, "GetSession before mapping")
	require.NotNil(t, before, "session missing before mapping")
	require.NotEqual(t, "canonical_app", before.Project, "project before mapping = %q, want stale project", before.Project)
	_, err = env.DB.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: worktreePrefix,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	appended := initial + testjsonl.NewSessionBuilder().
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	require.NoError(t, os.WriteFile(path, []byte(appended), 0o644), "WriteFile")

	err = env.Engine.SyncSingleSession(
		"mapped-worktree-single-incremental",
	)
	require.NoError(t, err, "SyncSingleSession")

	syncenv.AssertSessionMessageCount(
		t, env.DB, "mapped-worktree-single-incremental", 2,
	)
	assertSessionProject(
		t, env.DB, "mapped-worktree-single-incremental", "canonical_app",
	)
}

func TestSyncAllIncrementalAppliesWorktreeProjectMapping(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	root := t.TempDir()
	worktreePrefix := filepath.Join(root, "my-app.worktrees")
	sessionCwd := filepath.Join(worktreePrefix, "feature-login")
	initial := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Worktree mapped during normal append", sessionCwd).
		String()

	path := env.WriteClaudeSessionForProject(
		t, sessionCwd,
		"mapped-worktree-syncall-incremental.jsonl", initial,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	before, err := env.DB.GetSession(
		t.Context(), "mapped-worktree-syncall-incremental",
	)
	require.NoError(t, err, "GetSession before mapping")
	require.NotNil(t, before, "session missing before mapping")
	require.NotEqual(t, "canonical_app", before.Project, "project before mapping = %q, want stale project", before.Project)
	_, err = env.DB.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: worktreePrefix,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	appended := initial + testjsonl.NewSessionBuilder().
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	require.NoError(t, os.WriteFile(path, []byte(appended), 0o644), "WriteFile")

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	syncenv.AssertSessionMessageCount(
		t, env.DB, "mapped-worktree-syncall-incremental", 2,
	)
	assertSessionProject(
		t, env.DB, "mapped-worktree-syncall-incremental", "canonical_app",
	)
}

func TestResyncAllAppliesWorktreeProjectMappingDuringBulkWrites(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	root := t.TempDir()
	worktreePrefix := filepath.Join(root, "my-app.worktrees")
	sessionCwd := filepath.Join(worktreePrefix, "feature-login")
	_, err := env.DB.CreateWorktreeProjectMapping(
		t.Context(),
		db.WorktreeProjectMapping{
			Machine:    "local",
			PathPrefix: worktreePrefix,
			Project:    "canonical-app",
			Enabled:    true,
		},
	)
	require.NoError(t, err, "CreateWorktreeProjectMapping")

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Worktree mapped by resync", sessionCwd).
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()

	env.WriteClaudeSessionForProject(
		t, sessionCwd,
		"mapped-worktree-resync.jsonl", content,
	)

	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "ResyncAll aborted: %+v", stats)
	require.Equal(t, 1, stats.Synced, "ResyncAll synced = %d, want 1: %+v", stats.Synced, stats)

	assertSessionProject(
		t, env.DB, "mapped-worktree-resync", "canonical_app",
	)
}

func TestResyncAllWithOptionsIngestsContributors(t *testing.T) {
	t.Parallel()
	localRoot := t.TempDir()
	remoteRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(t, parser.AgentClaude, []string{localRoot})

	localPath := filepath.Join(localRoot, "project-local", "local-session.jsonl")
	remotePath := filepath.Join(remoteRoot, "project-remote", "remote-session.jsonl")
	dbtest.WriteTestFile(t, localPath, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "local rebuild message").String()))
	dbtest.WriteTestFile(t, remotePath, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarlyS1, "remote rebuild message").String()))
	olderPath := filepath.Join(localRoot, "archived", "older-active.jsonl")
	dbtest.WriteTestFile(t, olderPath, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "older active archive message").String()))
	require.Equal(t, 2, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.Remove(olderPath))
	observedBeforeSwap := false

	stats, err := env.Engine.ResyncAllWithOptions(
		t.Context(), nil, sync.RebuildOptions{Contributors: []sync.RebuildContributor{{
			Name: "remote-host",
			Config: sync.EngineConfig{
				AgentDirs:    map[parser.AgentType][]string{parser.AgentClaude: {remoteRoot}},
				Machine:      "remote-host",
				IDPrefix:     "remote~",
				PathRewriter: func(path string) string { return "remote:" + path },
				Ephemeral:    true,
			},
			AfterSync: func(_ *sync.Engine, tempDB *archivedb.DB) error {
				observedBeforeSwap = true
				assert.NotEqual(t, env.DB.Path(), tempDB.Path())
				assert.Equal(t, env.DB.Path()+"-resync", tempDB.Path())

				older, getErr := env.DB.GetSession(t.Context(), "older-active")
				require.NoError(t, getErr)
				require.NotNil(t, older, "active archive lost old row before swap")
				assertMessageContent(t, env.DB, "older-active", "older active archive message")
				page, searchErr := env.DB.Search(t.Context(), db.SearchFilter{
					Query: "older active archive message", Limit: 5,
				})
				require.NoError(t, searchErr)
				require.Len(t, page.Results, 1, "active search changed before swap")
				remote, getErr := env.DB.GetSession(t.Context(), "remote~remote-session")
				require.NoError(t, getErr)
				assert.Nil(t, remote, "contributor row reached active DB before swap")

				remote, getErr = tempDB.GetSession(t.Context(), "remote~remote-session")
				require.NoError(t, getErr)
				require.NotNil(t, remote, "contributor row missing from temporary DB")
				older, getErr = tempDB.GetSession(t.Context(), "older-active")
				require.NoError(t, getErr)
				assert.Nil(t, older, "orphan copy ran before contributor callback")
				return nil
			},
		}}},
	)
	require.NoError(t, err)
	require.True(t, observedBeforeSwap)
	require.False(t, stats.Aborted, "resync aborted: %+v", stats)
	assert.Equal(t, 2, stats.Synced)
	assert.Equal(t, 1, stats.OrphanedCopied)

	local, err := env.DB.GetSession(t.Context(), "local-session")
	require.NoError(t, err)
	require.NotNil(t, local)
	assert.Equal(t, "local", local.Machine)
	remote, err := env.DB.GetSession(t.Context(), "remote~remote-session")
	require.NoError(t, err)
	require.NotNil(t, remote)
	assert.Equal(t, "remote-host", remote.Machine)
	assert.Equal(t, "remote:"+remotePath, env.DB.GetSessionFilePath(t.Context(), remote.ID))
	older, err := env.DB.GetSession(t.Context(), "older-active")
	require.NoError(t, err)
	require.NotNil(t, older)

	for _, query := range []string{"local rebuild message", "remote rebuild message"} {
		page, searchErr := env.DB.Search(t.Context(), db.SearchFilter{Query: query, Limit: 5})
		require.NoError(t, searchErr)
		assert.Len(t, page.Results, 1, query)
	}
	require.Len(t, stats.RebuildPhases, 2)
	require.Len(t, env.Engine.LastSyncStats().RebuildPhases, 2)
	assert.Equal(t, "local", stats.RebuildPhases[0].Contributor)
	assert.EqualValues(t, 1, stats.RebuildPhases[0].BatchedWrites)
	assert.Equal(t, "remote-host", stats.RebuildPhases[1].Contributor)
	assert.EqualValues(t, 1, stats.RebuildPhases[1].BatchedWrites)
}

func TestResyncContributorFailureLeavesArchiveUnchanged(t *testing.T) {
	t.Parallel()
	localRoot := t.TempDir()
	remoteRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(t, parser.AgentClaude, []string{localRoot})
	oldPath := filepath.Join(localRoot, "old-project", "old-session.jsonl")
	dbtest.WriteTestFile(t, oldPath, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "durable old archive message").String()))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.Remove(oldPath))
	newPath := filepath.Join(localRoot, "new-project", "new-session.jsonl")
	dbtest.WriteTestFile(t, newPath, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarlyS1, "partial replacement message").String()))
	remotePath := filepath.Join(remoteRoot, "remote-project", "remote-session.jsonl")
	dbtest.WriteTestFile(t, remotePath, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarlyS5, "partial remote message").String()))

	afterSyncErr := errors.New("after sync failed")
	afterFailureErr := errors.New("after failure failed")
	var failureDB *archivedb.DB
	var failureWriterClosed bool
	stats, err := env.Engine.ResyncAllWithOptions(t.Context(), nil,
		sync.RebuildOptions{Contributors: []sync.RebuildContributor{{
			Name: "broken-remote",
			Config: sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {remoteRoot}},
				Machine:   "broken-remote",
				IDPrefix:  "broken~",
				Ephemeral: true,
			},
			AfterSync: func(*sync.Engine, *archivedb.DB) error { return afterSyncErr },
			AfterFailure: func(_ *sync.Engine, activeDB *archivedb.DB) error {
				failureDB = activeDB
				failureWriterClosed = activeDB.WriterClosed()
				if persistErr := activeDB.ReplaceRemoteSkippedFiles(t.Context(),
					"broken-remote", map[string]int64{"retry.jsonl": 42},
				); persistErr != nil {
					return errors.Join(afterFailureErr, persistErr)
				}
				return afterFailureErr
			},
		}}})
	require.Error(t, err)
	assert.True(t, stats.Aborted)
	var contributorErr *sync.RebuildContributorError
	require.ErrorAs(t, err, &contributorErr)
	assert.Equal(t, "broken-remote", contributorErr.Contributor)
	require.ErrorIs(t, err, afterSyncErr)
	require.ErrorIs(t, err, afterFailureErr)
	assert.Contains(t, stats.Warnings,
		`resync contributor "broken-remote" failed: after sync failed`)
	assert.Same(t, env.DB, failureDB)
	assert.False(t, failureWriterClosed,
		"AfterFailure must receive a writable active archive")
	retryState, loadErr := env.DB.LoadRemoteSkippedFiles(t.Context(), "broken-remote")
	require.NoError(t, loadErr)
	assert.Equal(t, map[string]int64{"retry.jsonl": 42}, retryState)

	oldSession, getErr := env.DB.GetSession(t.Context(), "old-session")
	require.NoError(t, getErr)
	require.NotNil(t, oldSession)
	newSession, getErr := env.DB.GetSession(t.Context(), "new-session")
	require.NoError(t, getErr)
	assert.Nil(t, newSession)
	page, searchErr := env.DB.Search(t.Context(), db.SearchFilter{
		Query: "durable old archive message", Limit: 5,
	})
	require.NoError(t, searchErr)
	require.Len(t, page.Results, 1)
	assert.NoFileExists(t, env.DB.Path()+"-resync")
	assert.NoFileExists(t, env.DB.Path()+"-resync-wal")
	assert.NoFileExists(t, env.DB.Path()+"-resync-shm")
}

func TestResyncEmptyContributorDoesNotAbortNonEmptyLocalRebuild(t *testing.T) {
	t.Parallel()
	localRoot := t.TempDir()
	emptyRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(t, parser.AgentClaude, []string{localRoot})
	dbtest.WriteTestFile(t, filepath.Join(localRoot, "project", "local.jsonl"),
		[]byte(testjsonl.NewSessionBuilder().
			AddClaudeUser(syncenv.TsZero, "nonempty local rebuild").String()))

	stats, err := env.Engine.ResyncAllWithOptions(t.Context(), nil,
		sync.RebuildOptions{Contributors: []sync.RebuildContributor{{
			Name: "empty",
			Config: sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {emptyRoot}},
				Machine:   "empty",
				IDPrefix:  "empty~",
				Ephemeral: true,
			},
		}}})
	require.NoError(t, err)
	assert.False(t, stats.Aborted, "resync aborted: %+v", stats)
	assert.Equal(t, 1, stats.Synced)
	assert.EqualValues(t, 1, stats.RebuildPhases[0].BatchedWrites)
	assert.Zero(t, stats.RebuildPhases[1].BatchedWrites)
	syncenv.AssertSessionMessageCount(t, env.DB, "local", 1)
}

func TestResyncAllExcludesExistingClaudeUsageProbe(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	const sessionID = "usage-probe"
	usageCmd := "<command-name>/usage</command-name>\n" +
		"            <command-message>usage</command-message>\n" +
		"            <command-args></command-args>"
	content := testjsonl.ClaudeUserJSON(usageCmd, syncenv.TsEarly)
	path := env.WriteClaudeSession(
		t, "ClaudeProbe", sessionID+".jsonl", content,
	)

	size := int64(len(content))
	mtime := time.Now().Add(-time.Hour).UnixNano()
	firstMessage := "/usage"
	startedAt := syncenv.TsEarly
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               sessionID,
		Project:          "ClaudeProbe",
		Machine:          "local",
		Agent:            string(parser.AgentClaude),
		FirstMessage:     &firstMessage,
		StartedAt:        &startedAt,
		EndedAt:          &startedAt,
		MessageCount:     1,
		UserMessageCount: 1,
		FilePath:         &path,
		FileSize:         &size,
		FileMtime:        &mtime,
	}), "seed stale /usage probe row")
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(),
		sessionID, db.CurrentDataVersion()-1,
	), "seed stale data_version")

	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "ResyncAll aborted: %+v", stats)
	assert.Equal(t, 0, stats.OrphanedCopied,
		"usage probe must not be copied back as an orphan")

	got, err := env.DB.GetSession(t.Context(), sessionID)
	require.NoError(t, err, "GetSession after ResyncAll")
	assert.Nil(t, got, "stale /usage probe row must be excluded")
	assert.False(t, env.DB.IsSessionExcluded(t.Context(), sessionID),
		"parser exclusions must not become permanent user deletions")
}

func TestResyncAllTombstonesOmittedStaleClaudeFork(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	original := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"orig-resync","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"orig-resync","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	pureReplay := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"fork-resync","sessionKind":"bg","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"fork-resync","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	env.WriteClaudeSession(t, "project", "orig-resync.jsonl", original)
	forkPath := env.WriteClaudeSession(
		t, "project", "fork-resync.jsonl", pureReplay,
	)

	parentID := "fork-resync"
	staleID := parentID + "-11111111-2222-4333-8444-555555555555"
	result, err := env.DB.WriteSessionBatch([]db.SessionBatchWrite{{
		Session: db.Session{
			ID:               staleID,
			Project:          "project",
			Machine:          "local",
			Agent:            "claude",
			ParentSessionID:  &parentID,
			RelationshipType: "fork",
			FilePath:         &forkPath,
		},
		Messages: []db.Message{{
			SessionID: staleID,
			Ordinal:   0,
			Role:      "user",
			Content:   "archived fork message",
		}},
	}})
	require.NoError(t, err)
	require.Equal(t, 1, result.WrittenSessions)
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), staleID, 0))
	require.NoError(t, env.DB.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: staleID, Machine: "local", Agent: "claude", FilePath: forkPath,
		}},
	))

	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "ResyncAll aborted: %+v", stats)

	stale, err := env.DB.GetSessionFull(t.Context(), staleID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, stale)
	messages, err := env.DB.GetAllMessages(t.Context(), staleID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "archived fork message", messages[0].Content)
}

func TestResyncContributorTombstonesOmittedStaleClaudeFork(t *testing.T) {
	t.Parallel()
	localRoot := t.TempDir()
	remoteRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(t, parser.AgentClaude, []string{localRoot})
	dbtest.WriteTestFile(t, filepath.Join(localRoot, "local", "local.jsonl"),
		[]byte(testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsZero, "local").String()))
	pureReplay := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"fork-remote","sessionKind":"bg","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"fork-remote","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	remotePath := filepath.Join(remoteRoot, "remote", "fork-remote.jsonl")
	dbtest.WriteTestFile(t, remotePath, []byte(pureReplay))
	storedPath := "remote:" + remotePath

	parentID := "remote~fork-remote"
	staleID := parentID + "-11111111-2222-4333-8444-555555555555"
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               staleID,
		Project:          "remote",
		Machine:          "remote",
		Agent:            "claude",
		ParentSessionID:  &parentID,
		RelationshipType: "fork",
		FilePath:         &storedPath,
	}))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), staleID, 0))
	require.NoError(t, env.DB.BaselineActiveSessionSourceOwnerships(
		t.Context(), []db.SessionSourceOwnership{{
			ID: staleID, Machine: "remote", Agent: "claude", FilePath: storedPath,
		}},
	))

	stats, err := env.Engine.ResyncAllWithOptions(t.Context(), nil,
		sync.RebuildOptions{Contributors: []sync.RebuildContributor{{
			Name: "remote",
			Config: sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {remoteRoot}},
				Machine:   "remote", IDPrefix: "remote~", Ephemeral: true,
				PathRewriter: func(path string) string { return "remote:" + path },
			},
		}}})
	require.NoError(t, err)
	require.False(t, stats.Aborted, "resync aborted: %+v", stats)

	stale, err := env.DB.GetSessionFull(t.Context(), staleID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, stale)
}

func TestResyncContributorExclusionIsNotRestoredAsOrphan(t *testing.T) {
	t.Parallel()
	localRoot := t.TempDir()
	remoteRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(t, parser.AgentClaude, []string{localRoot})
	dbtest.WriteTestFile(t, filepath.Join(localRoot, "local", "local.jsonl"),
		[]byte(testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsZero, "local").String()))

	const rawID = "remote-usage-probe"
	const storedID = "remote~remote-usage-probe"
	usageCmd := "<command-name>/usage</command-name>\n" +
		"<command-message>usage</command-message>\n<command-args></command-args>"
	content := testjsonl.ClaudeUserJSON(usageCmd, syncenv.TsEarly)
	path := filepath.Join(remoteRoot, "remote", rawID+".jsonl")
	dbtest.WriteTestFile(t, path, []byte(content))
	storedPath := "remote:" + path
	size := int64(len(content))
	mtime := time.Now().Add(-time.Hour).UnixNano()
	firstMessage := "/usage"
	startedAt := syncenv.TsEarly
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID: storedID, Project: "remote", Machine: "remote", Agent: string(parser.AgentClaude),
		FirstMessage: &firstMessage, StartedAt: &startedAt, EndedAt: &startedAt,
		MessageCount: 1, UserMessageCount: 1, FilePath: &storedPath,
		FileSize: &size, FileMtime: &mtime,
	}))

	stats, err := env.Engine.ResyncAllWithOptions(t.Context(), nil,
		sync.RebuildOptions{Contributors: []sync.RebuildContributor{{
			Name: "remote",
			Config: sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {remoteRoot}},
				Machine:   "remote", IDPrefix: "remote~", Ephemeral: true,
				PathRewriter: func(path string) string { return "remote:" + path },
			},
		}}})
	require.NoError(t, err)
	require.False(t, stats.Aborted, "resync aborted: %+v", stats)
	assert.Zero(t, stats.OrphanedCopied)
	got, getErr := env.DB.GetSession(t.Context(), storedID)
	require.NoError(t, getErr)
	assert.Nil(t, got)
}

func TestResyncContributorPreservesPinnedAndTrashedRemoteState(t *testing.T) {
	t.Parallel()
	localRoot := t.TempDir()
	remoteRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(t, parser.AgentClaude, []string{localRoot})
	dbtest.WriteTestFile(t, filepath.Join(localRoot, "local", "local.jsonl"),
		[]byte(testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsZero, "local").String()))
	remotePath := filepath.Join(remoteRoot, "remote", "remote-trash.jsonl")
	dbtest.WriteTestFile(t, remotePath, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "preserved remote prompt").
		AddClaudeAssistant(syncenv.TsEarlyS1, "preserved remote reply").String()))
	remoteConfig := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {remoteRoot}},
		Machine:   "remote", IDPrefix: "remote~", Ephemeral: true,
		PathRewriter: func(path string) string { return "remote:" + path },
	}
	remoteEngine := sync.NewEngine(t.Context(), env.DB, remoteConfig)
	require.Equal(t, 1, remoteEngine.SyncAll(t.Context(), nil).Synced)
	remoteEngine.Close()
	msgs := syncenv.FetchMessages(t, env.DB, "remote~remote-trash")
	require.Len(t, msgs, 2)
	note := "keep this remote message"
	_, err := env.DB.PinMessage(t.Context(), "remote~remote-trash", msgs[1].ID, &note)
	require.NoError(t, err)
	require.NoError(t, env.DB.SoftDeleteSession(t.Context(), "remote~remote-trash"))

	stats, err := env.Engine.ResyncAllWithOptions(t.Context(), nil,
		sync.RebuildOptions{Contributors: []sync.RebuildContributor{{
			Name: "remote", Config: remoteConfig,
		}}})
	require.NoError(t, err)
	require.False(t, stats.Aborted, "resync aborted: %+v", stats)
	full, err := env.DB.GetSessionFull(t.Context(), "remote~remote-trash")
	require.NoError(t, err)
	require.NotNil(t, full)
	assert.NotNil(t, full.DeletedAt)
	preservedMessages := syncenv.FetchMessages(t, env.DB, "remote~remote-trash")
	require.Len(t, preservedMessages, 2)
	assert.Equal(t, "preserved remote prompt", preservedMessages[0].Content)
	assert.Equal(t, "preserved remote reply", preservedMessages[1].Content)
	pins, err := env.DB.ListPinnedMessages(t.Context(), "remote~remote-trash", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	require.NotNil(t, pins[0].Note)
	assert.Equal(t, note, *pins[0].Note)
}

type usageParityProvider struct {
	parser.ProviderBase
	source parser.SourceRef
	result parser.ParseResult
}

func (p *usageParityProvider) Discover(context.Context) ([]parser.SourceRef, error) {
	return []parser.SourceRef{p.source}, nil
}

func (p *usageParityProvider) Fingerprint(
	context.Context, parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return parser.SourceFingerprint{
		Key: p.source.FingerprintKey, Size: 128, MTimeNS: 1_700_000_000_000_000_000,
	}, nil
}

func (p *usageParityProvider) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	return parser.ParseOutcome{
		Results:           []parser.ParseResultOutcome{{Result: p.result}},
		ResultSetComplete: true,
	}, nil
}

type usageParityFactory struct{ provider *usageParityProvider }

func (f usageParityFactory) Definition() parser.AgentDef {
	return f.provider.Definition()
}

func (f usageParityFactory) Capabilities() parser.Capabilities {
	return f.provider.Capabilities()
}

func (f usageParityFactory) NewProvider(parser.ProviderConfig) parser.Provider {
	return f.provider
}

type mappingLifecycleProvider struct {
	parser.ProviderBase
	source  parser.SourceRef
	results []parser.ParseResult
}

func (p *mappingLifecycleProvider) Discover(context.Context) ([]parser.SourceRef, error) {
	return []parser.SourceRef{p.source}, nil
}

func (p *mappingLifecycleProvider) Fingerprint(
	context.Context, parser.SourceRef,
) (parser.SourceFingerprint, error) {
	return parser.SourceFingerprint{
		Key: p.source.FingerprintKey, Size: 256,
		MTimeNS: 1_700_000_000_000_000_000,
	}, nil
}

func (p *mappingLifecycleProvider) Parse(
	context.Context, parser.ParseRequest,
) (parser.ParseOutcome, error) {
	outcomes := make([]parser.ParseResultOutcome, 0, len(p.results))
	for _, result := range p.results {
		outcomes = append(outcomes, parser.ParseResultOutcome{Result: result})
	}
	return parser.ParseOutcome{Results: outcomes, ResultSetComplete: true}, nil
}

type mappingLifecycleFactory struct{ provider *mappingLifecycleProvider }

func (f mappingLifecycleFactory) Definition() parser.AgentDef {
	return f.provider.Definition()
}

func (f mappingLifecycleFactory) Capabilities() parser.Capabilities {
	return f.provider.Capabilities()
}

func (f mappingLifecycleFactory) NewProvider(parser.ProviderConfig) parser.Provider {
	return f.provider
}

func TestReclassificationSurvivesRemoteResyncLifecycle(t *testing.T) {
	const (
		machine       = "remote-example-host"
		sourceProject = "source_project"
		targetProject = "target_project"
		root          = "/srv/custom-worktrees/sample-branch"
		orphanRoot    = "/srv/custom-worktrees/orphan-branch"
	)
	ctx := t.Context()
	for _, tc := range []struct {
		name          string
		mappingAction string
		wantLive      string
	}{
		{name: "enabled mapping reclassifies reparsed live session", wantLive: targetProject},
		{name: "disabled mapping lets live session revert", mappingAction: "disable", wantLive: sourceProject},
		{name: "deleted mapping lets live session revert", mappingAction: "delete", wantLive: sourceProject},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sourcePath := filepath.Join(t.TempDir(), "mapping-lifecycle.fixture")
			dbtest.WriteTestFile(t, sourcePath, []byte("fixture"))
			newResult := func(id, cwd string) parser.ParseResult {
				return parser.ParseResult{Session: parser.ParsedSession{
					ID: id, Project: sourceProject, Machine: machine,
					Agent: parser.AgentCowork, Cwd: cwd,
					StartedAt:    time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC),
					FirstMessage: "lifecycle fixture", MessageCount: 1,
					UserMessageCount: 1,
					File: parser.FileInfo{
						Path: sourcePath, Size: 256,
						Mtime: 1_700_000_000_000_000_000,
					},
				}, Messages: []parser.ParsedMessage{{
					Ordinal: 0, Role: parser.RoleUser, Content: "lifecycle fixture",
					Timestamp: time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC),
				}}}
			}
			provider := &mappingLifecycleProvider{
				Def: parser.AgentDef{Type: parser.AgentCowork, FileBased: true},
				Caps: parser.Capabilities{Source: parser.SourceCapabilities{
					DiscoverSources:      parser.CapabilitySupported,
					CompositeFingerprint: parser.CapabilitySupported,
				}},
				source: parser.SourceRef{
					Provider: parser.AgentCowork, Key: sourcePath,
					DisplayPath: sourcePath, FingerprintKey: sourcePath,
				},
				results: []parser.ParseResult{
					newResult("live-empty-cwd", ""),
					newResult("live-evidence", root),
					newResult("orphaned", orphanRoot),
				},
			}
			database := dbtest.OpenTestDB(t)
			remoteConfig := sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCowork: {filepath.Dir(sourcePath)}},
				Machine:   machine, IDPrefix: machine + "~", Ephemeral: true,
				ProviderFactories: []parser.ProviderFactory{
					mappingLifecycleFactory{provider: provider},
				},
				ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
					parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
				},
			}
			remoteEngine := sync.NewEngine(ctx, database, remoteConfig)
			require.Equal(t, 3, remoteEngine.SyncAll(ctx, nil).Synced)
			remoteEngine.Close()

			mapping, err := database.CreateWorktreeProjectMapping(
				ctx, db.WorktreeProjectMapping{
					Machine: machine, PathPrefix: "/srv/custom-worktrees",
					Layout: db.WorktreeMappingLayoutExplicit, Project: targetProject,
					OriginalProject: sourceProject, Enabled: true,
				},
			)
			require.NoError(t, err)
			applied, err := database.ApplyWorktreeProjectMappings(ctx, machine)
			require.NoError(t, err)
			require.Equal(t, 3, applied.UpdatedSessions)
			switch tc.mappingAction {
			case "disable":
				mapping.Enabled = false
				_, err = database.UpdateWorktreeProjectMapping(ctx, machine, mapping.ID, mapping)
				require.NoError(t, err)
			case "delete":
				require.NoError(t, database.DeleteWorktreeProjectMapping(
					ctx, machine, mapping.ID,
				))
			}

			provider.results = []parser.ParseResult{
				newResult("live-empty-cwd", ""),
				newResult("live-evidence", root),
			}
			engine := sync.NewEngine(ctx, database, sync.EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			stats, err := engine.ResyncAllWithOptions(ctx, nil,
				sync.RebuildOptions{Contributors: []sync.RebuildContributor{{
					Name: "remote-example", Config: remoteConfig,
				}}},
			)
			require.NoError(t, err)
			require.False(t, stats.Aborted, "resync aborted: %+v", stats)
			assert.Equal(t, 1, stats.OrphanedCopied)
			for id, wantProject := range map[string]string{
				machine + "~live-empty-cwd": tc.wantLive,
				machine + "~orphaned":       targetProject,
			} {
				session, getErr := database.GetSession(ctx, id)
				require.NoError(t, getErr)
				require.NotNil(t, session, id)
				assert.Equal(t, wantProject, session.Project, id)
			}
			snapshots, err := database.ListSessionProjectIdentitySnapshots(ctx)
			require.NoError(t, err)
			for _, snapshot := range snapshots {
				assert.Equal(t, sourceProject, snapshot.Project, snapshot.SessionID)
			}
			targetObservations, err := database.ListProjectIdentityObservations(
				ctx, []string{targetProject},
			)
			require.NoError(t, err)
			sourceObservations, err := database.ListProjectIdentityObservations(
				ctx, []string{sourceProject},
			)
			require.NoError(t, err)
			targetRoots := make(map[string]struct{}, len(targetObservations))
			for _, observation := range targetObservations {
				targetRoots[observation.RootPath] = struct{}{}
			}
			sourceRoots := make(map[string]struct{}, len(sourceObservations))
			for _, observation := range sourceObservations {
				sourceRoots[observation.RootPath] = struct{}{}
			}
			if tc.mappingAction == "" {
				assert.Contains(t, targetRoots, root)
				assert.Contains(t, targetRoots, orphanRoot)
				assert.Empty(t, sourceRoots,
					"former aggregate evidence must be tombstoned after every live row moves")
			} else {
				assert.Contains(t, sourceRoots, root,
					"reverted live evidence must return to the source project")
				assert.NotContains(t, targetRoots, root,
					"reverted live evidence must leave no stale target aggregate")
				assert.Contains(t, targetRoots, orphanRoot,
					"the mapped orphan must retain its valid target aggregate")
			}
		})
	}
}

func newUsageParityProvider(sourcePath, machine string) *usageParityProvider {
	const rawID = "usage-equivalent"
	messageOrdinal := 0
	costUSD := money.MustParseDollars("0.0125")
	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return &usageParityProvider{
		Def: parser.AgentDef{Type: parser.AgentCowork, FileBased: true},
		Caps: parser.Capabilities{Source: parser.SourceCapabilities{
			DiscoverSources:      parser.CapabilitySupported,
			CompositeFingerprint: parser.CapabilitySupported,
		}},
		source: parser.SourceRef{
			Provider: parser.AgentCowork, Key: sourcePath,
			DisplayPath: sourcePath, FingerprintKey: sourcePath,
		},
		result: parser.ParseResult{
			Session: parser.ParsedSession{
				ID: rawID, Project: "usage-parity", Machine: machine,
				Agent: parser.AgentCowork, StartedAt: started, EndedAt: started,
				FirstMessage: "usage parity fixture", MessageCount: 1,
				UserMessageCount: 1,
				File: parser.FileInfo{
					Path: sourcePath, Size: 128, Mtime: 1_700_000_000_000_000_000,
				},
			},
			Messages: []parser.ParsedMessage{{
				Ordinal: 0, Role: parser.RoleUser,
				Content: "usage parity fixture", Timestamp: started,
			}},
			UsageEvents: []parser.ParsedUsageEvent{{
				SessionID: rawID, MessageOrdinal: &messageOrdinal,
				Source: "literal-provider-usage", Model: "literal-model-v1",
				InputTokens: 101, OutputTokens: 37,
				CacheCreationInputTokens: 23, CacheReadInputTokens: 19,
				ReasoningTokens: 11, Cost: &costUSD,
				CostStatus: "exact", CostSource: "literal-fixture",
				OccurredAt: "2026-01-02T03:04:05Z",
				DedupKey:   "usage-equivalent:event-1",
			}},
		},
	}
}

func TestResyncContributorPersistsEquivalentUsageEvents(t *testing.T) {
	t.Parallel()
	localRoot := t.TempDir()
	remoteRoot := t.TempDir()
	localProvider := newUsageParityProvider(
		filepath.Join(localRoot, "usage-equivalent.fixture"), "local",
	)
	remoteProvider := newUsageParityProvider(
		filepath.Join(remoteRoot, "usage-equivalent.fixture"), "remote",
	)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCowork: {localRoot}},
		Machine:   "local",
		ProviderFactories: []parser.ProviderFactory{
			usageParityFactory{provider: localProvider},
		},
		ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
			parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
		},
	})
	t.Cleanup(engine.Close)

	stats, err := engine.ResyncAllWithOptions(t.Context(), nil,
		sync.RebuildOptions{Contributors: []sync.RebuildContributor{{
			Name: "remote",
			Config: sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCowork: {remoteRoot}},
				Machine:   "remote", IDPrefix: "remote~", Ephemeral: true,
				ProviderFactories: []parser.ProviderFactory{
					usageParityFactory{provider: remoteProvider},
				},
				ProviderMigrationModes: map[parser.AgentType]parser.ProviderMigrationMode{
					parser.AgentCowork: parser.ProviderMigrationProviderAuthoritative,
				},
			},
		}}})
	require.NoError(t, err)
	require.False(t, stats.Aborted, "resync aborted: %+v", stats)

	localEvents, err := database.GetUsageEvents(t.Context(), "usage-equivalent")
	require.NoError(t, err)
	require.Len(t, localEvents, 1)
	remoteEvents, err := database.GetUsageEvents(t.Context(), "remote~usage-equivalent")
	require.NoError(t, err)
	require.Len(t, remoteEvents, 1)

	localEvent := localEvents[0]
	remoteEvent := remoteEvents[0]
	assert.Equal(t, "usage-equivalent", localEvent.SessionID)
	assert.Equal(t, "remote~usage-equivalent", remoteEvent.SessionID)
	localEvent.ID = 0
	remoteEvent.ID = 0
	remoteEvent.SessionID = localEvent.SessionID
	assert.Equal(t, localEvent, remoteEvent,
		"contributor usage must differ only by its persisted session namespace")

	messageOrdinal := 0
	costUSD := money.MustParseDollars("0.0125")
	assert.Equal(t, db.UsageEvent{
		SessionID: "usage-equivalent", MessageOrdinal: &messageOrdinal,
		Source: "literal-provider-usage", Model: "literal-model-v1",
		InputTokens: 101, OutputTokens: 37,
		CacheCreationInputTokens: 23, CacheReadInputTokens: 19,
		ReasoningTokens: 11, Cost: &costUSD,
		CostStatus: "exact", CostSource: "literal-fixture",
		OccurredAt: "2026-01-02T03:04:05Z",
		DedupKey:   "usage-equivalent:event-1",
	}, localEvent)
}

func TestResyncContributorPreservesAnnotationsOrphansAndOtherHosts(t *testing.T) {
	t.Parallel()
	localRoot := t.TempDir()
	remoteRoot := t.TempDir()
	otherRoot := t.TempDir()
	env := syncenv.SetupAgentDirs(t, parser.AgentClaude, []string{localRoot})
	dbtest.WriteTestFile(t, filepath.Join(localRoot, "local", "local.jsonl"),
		[]byte(testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsZero, "local").String()))
	remoteCurrent := filepath.Join(remoteRoot, "remote", "annotated.jsonl")
	remoteOrphan := filepath.Join(remoteRoot, "remote", "remote-orphan.jsonl")
	dbtest.WriteTestFile(t, remoteCurrent, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "annotated remote").String()))
	dbtest.WriteTestFile(t, remoteOrphan, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarlyS1, "remote orphan").String()))
	remoteConfig := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {remoteRoot}},
		Machine:   "remote", IDPrefix: "remote~", Ephemeral: true,
	}
	remoteEngine := sync.NewEngine(t.Context(), env.DB, remoteConfig)
	require.Equal(t, 2, remoteEngine.SyncAll(t.Context(), nil).Synced)
	remoteEngine.Close()
	annotation := "user annotation survives"
	require.NoError(t, env.DB.RenameSession(t.Context(), "remote~annotated", &annotation))
	require.NoError(t, os.Remove(remoteOrphan))

	otherPath := filepath.Join(otherRoot, "other", "other-host.jsonl")
	dbtest.WriteTestFile(t, otherPath, []byte(testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarlyS5, "other host archive").String()))
	otherEngine := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {otherRoot}},
		Machine:   "other", IDPrefix: "other~", Ephemeral: true,
	})
	require.Equal(t, 1, otherEngine.SyncAll(t.Context(), nil).Synced)
	otherEngine.Close()
	require.NoError(t, os.Remove(otherPath))

	stats, err := env.Engine.ResyncAllWithOptions(t.Context(), nil,
		sync.RebuildOptions{Contributors: []sync.RebuildContributor{{
			Name: "remote", Config: remoteConfig,
		}}})
	require.NoError(t, err)
	require.False(t, stats.Aborted, "resync aborted: %+v", stats)
	assert.Equal(t, 2, stats.OrphanedCopied)
	annotated, err := env.DB.GetSession(t.Context(), "remote~annotated")
	require.NoError(t, err)
	require.NotNil(t, annotated)
	require.NotNil(t, annotated.DisplayName)
	assert.Equal(t, annotation, *annotated.DisplayName)
	for _, id := range []string{"remote~remote-orphan", "other~other-host"} {
		session, getErr := env.DB.GetSession(t.Context(), id)
		require.NoError(t, getErr)
		assert.NotNil(t, session, id)
	}
}

func TestSyncEngineCodex(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentCodex)

	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, "test-uuid", "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Add tests").
		AddCodexMessage(syncenv.TsEarlyS5, "assistant", "Adding test coverage.").
		String()

	env.WriteCodexSession(
		t, filepath.Join("2024", "01", "15"),
		"rollout-20240115-test-uuid.jsonl", content,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1, Skipped: 0})

	assertSessionProject(t, env.DB, "codex:test-uuid", "api")
	syncenv.AssertSessionState(t, env.DB, "codex:test-uuid", func(sess *db.Session) {
		assert.Equal(t, "codex", sess.Agent, "agent = %q", sess.Agent)
	})
}

func TestSyncEngineCodexSubagentLineage(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentCodex)
	const (
		parentID = "01900000-0000-7000-8000-000000000001"
		childID  = "01900000-0000-7000-8000-000000000002"
	)

	parentContent := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(parentID, "/tmp/project", "user", syncenv.TsEarly),
		testjsonl.CodexMsgJSON("user", "delegate the task", syncenv.TsEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"spawn_agent", "call_spawn",
			map[string]any{"task_name": "identity_lifecycle"}, syncenv.TsEarlyS5,
		),
	)
	childContent := testjsonl.JoinJSONL(
		testjsonl.CodexSubagentSessionMetaJSON(
			childID, parentID, "/tmp/project", "user",
			"2024-01-01T10:01:00Z",
		),
		testjsonl.CodexMsgJSON(
			"assistant", "subtask complete", "2024-01-01T10:01:05Z",
		),
	)

	parentPath := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "15"),
		"rollout-20240115-parent.jsonl", parentContent,
	)
	env.WriteCodexSession(
		t, filepath.Join("2024", "01", "15"),
		"rollout-20240115-child.jsonl", childContent,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2, Synced: 2,
	})

	syncenv.AssertSessionState(t, env.DB, "codex:"+childID, func(sess *db.Session) {
		require.NotNil(t, sess.ParentSessionID)
		assert.Equal(t, "codex:"+parentID, *sess.ParentSessionID)
		assert.Equal(t, "subagent", sess.RelationshipType)
	})

	var linkedID sql.NullString
	err := env.DB.Reader().QueryRow(t.Context(), `
		SELECT subagent_session_id
		FROM tool_calls
		WHERE session_id = ? AND tool_use_id = ?`,
		"codex:"+parentID, "call_spawn",
	).Scan(&linkedID)
	require.NoError(t, err)
	assert.False(t, linkedID.Valid)

	appended := testjsonl.CodexSubagentActivityJSON(
		"started", "call_spawn", childID,
		"/root/identity_lifecycle", "2024-01-01T10:01:00Z",
	)
	f, err := os.OpenFile(parentPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, writeErr := f.WriteString(appended + "\n")
	closeErr := f.Close()
	require.NoError(t, writeErr)
	require.NoError(t, closeErr)

	env.Engine.SyncPaths([]string{parentPath})

	err = env.DB.Reader().QueryRow(t.Context(), `
		SELECT subagent_session_id
		FROM tool_calls
		WHERE session_id = ? AND tool_use_id = ?`,
		"codex:"+parentID, "call_spawn",
	).Scan(&linkedID)
	require.NoError(t, err)
	require.True(t, linkedID.Valid)
	assert.Equal(t, "codex:"+childID, linkedID.String)
}

func TestSyncEngineProgress(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupFocused(
		t, parser.AgentClaude, parser.AgentForge, parser.AgentPiebald,
	)

	msg := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "msg").
		String()

	var firstClaudePath string
	for _, name := range []string{"a", "b", "c"} {
		path := env.WriteClaudeSession(
			t, "test-proj", name+".jsonl", msg,
		)
		if firstClaudePath == "" {
			firstClaudePath = path
		}
	}
	piebald := syncenv.CreatePiebaldDB(t, env.PiebaldDir)
	piebald.AddChat(t, 42, "Piebald", "Prompt.", "Answer.", "2026-05-01T10:05:00Z")
	forge := syncenv.CreateForgeDB(t, env.ForgeDir)
	forge.AddConversation(
		t, "progress-forge", "Forge Progress",
		syncenv.ForgeTestContext(t, "Forge prompt.", "Forge answer."),
		"2026-05-02 09:58:15.741021507",
		"2026-05-02 10:00:16.848497543",
		`{"input_tokens":100,"output_tokens":10,"cached_input_tokens":20}`,
	)

	var progressCalls int
	var firstTotal int
	var last sync.Progress
	var events []sync.Progress
	var seenCurrent sync.Progress
	env.Engine.SyncAll(t.Context(), func(p sync.Progress) {
		progressCalls++
		if firstTotal == 0 {
			firstTotal = p.SessionsTotal
		}
		last = p
		events = append(events, p)
		if seenCurrent.Phase == "" {
			current, ok := env.Engine.CurrentProgress()
			require.True(t, ok, "CurrentProgress should be available during sync")
			assert.Equal(t, p.Phase, current.Phase, "current progress phase")
			assert.Equal(t, p.SessionsTotal, current.SessionsTotal, "current progress total")
			seenCurrent = current
		}
	})

	assert.NotZero(t, progressCalls, "expected progress callbacks")
	assert.Equal(t, 3, firstTotal,
		"the initial total contains file sources before streamed DB discovery")
	assert.Equal(t, 5, last.SessionsDone, "last progress = %d/%d, want 5/5", last.SessionsDone, last.SessionsTotal)
	assert.Equal(t, 5, last.SessionsTotal, "last progress = %d/%d, want 5/5", last.SessionsDone, last.SessionsTotal)
	requireProgressDoneOnce(t, events, 5)
	require.NotEmpty(t, seenCurrent.Phase, "expected progress to be observed")
	_, ok := env.Engine.CurrentProgress()
	assert.False(t, ok, "CurrentProgress should be cleared after sync")
	requireDiscoveryBeforeSyncing(t, events, false)

	progressCalls = 0
	firstTotal = 0
	last = sync.Progress{}
	events = nil
	env.Engine.SyncAll(t.Context(), func(p sync.Progress) {
		progressCalls++
		if firstTotal == 0 {
			firstTotal = p.SessionsTotal
		}
		last = p
		events = append(events, p)
	})
	assert.NotZero(t, progressCalls, "expected progress callbacks on second sync")
	assert.Equal(t, 3, firstTotal,
		"the initial total contains file sources before streamed DB discovery")
	assert.Equal(t, 5, last.SessionsDone, "second last progress = %d/%d, want 5/5", last.SessionsDone, last.SessionsTotal)
	assert.Equal(t, 5, last.SessionsTotal, "second last progress = %d/%d, want 5/5", last.SessionsDone, last.SessionsTotal)
	requireProgressDoneOnce(t, events, 5)

	env.Engine.SyncPaths([]string{firstClaudePath})
	_, ok = env.Engine.CurrentProgress()
	assert.False(t, ok, "CurrentProgress should be cleared after SyncPaths")

	var resyncEvents []sync.Progress
	stats := env.Engine.ResyncAll(t.Context(), func(p sync.Progress) {
		resyncEvents = append(resyncEvents, p)
	})
	require.False(t, stats.Aborted, "resync aborted: %+v", stats.Warnings)
	var finalizingDetails []string
	finalizingStarted := false
	for _, event := range resyncEvents {
		if finalizingStarted {
			assert.NotEqual(t, sync.PhaseSyncing, event.Phase,
				"bulk provider progress must not replace finalization status")
		}
		if event.Phase != sync.PhaseFinalizing {
			continue
		}
		finalizingStarted = true
		assert.True(t, event.Resync)
		assert.Zero(t, event.SessionsTotal)
		assert.Zero(t, event.SessionsDone)
		assert.Zero(t, event.MessagesIndexed)
		finalizingDetails = append(finalizingDetails, event.Detail)
	}
	assert.Equal(t, []string{
		"Finalizing sync: committing session writes",
		"Finalizing sync: saving session source state",
		"Finalizing sync: linking file-backed subagent sessions",
		"Finalizing sync: repairing subagent relationships",
		"Finalizing sync: releasing parsed-session memory",
		"Finalizing sync: checking database-backed sessions",
		"Finalizing sync: linking all subagent sessions",
		"Finalizing sync: saving the skip cache",
		"Checkpointing rebuilt database",
		"Closing rebuilt database",
	}, finalizingDetails)

	if env.DB.HasFTS(t.Context()) {
		var fts sync.Progress
		for _, event := range resyncEvents {
			if event.Phase == sync.PhaseRebuildingSearch {
				fts = event
				break
			}
		}
		require.Equal(t, sync.PhaseRebuildingSearch, fts.Phase, "missing FTS rebuild progress event; events=%+v", resyncEvents)
		assert.True(t, fts.Resync, "FTS progress should identify full resync")
		assert.Contains(t, fts.Detail, "Rebuilding search index")
		assert.Contains(t, fts.Hint, "may take a while")
	}

	requireDiscoveryBeforeSyncing(t, resyncEvents, true)
}

func requireProgressDoneOnce(t *testing.T, events []sync.Progress, wantTotal int) {
	t.Helper()

	require.NotEmpty(t, events, "expected progress callbacks")
	var doneCount int
	firstDoneIdx := -1
	for i, e := range events {
		if e.Phase == sync.PhaseDone {
			doneCount++
			if firstDoneIdx == -1 {
				firstDoneIdx = i
			}
		}
	}
	require.Equal(t, 1, doneCount, "PhaseDone emitted %d times, want exactly 1; events=%+v", doneCount, events)
	require.Equal(t, len(events)-1, firstDoneIdx, "PhaseDone at index %d, want last event (index %d)", firstDoneIdx, len(events)-1)
	last := events[len(events)-1]
	require.Equal(t, last.SessionsTotal, last.SessionsDone, "final progress = %d/%d, want done", last.SessionsDone, last.SessionsTotal)
	require.Equal(t, wantTotal, last.SessionsTotal, "final progress = %d/%d, want %d/%d", last.SessionsDone, last.SessionsTotal, wantTotal, wantTotal)
	var peakMessages int
	for _, e := range events {
		if e.MessagesIndexed > peakMessages {
			peakMessages = e.MessagesIndexed
		}
	}
	require.GreaterOrEqual(t, last.MessagesIndexed, peakMessages,
		"final MessagesIndexed = %d regressed from peak %d", last.MessagesIndexed, peakMessages)
}

func requireDiscoveryBeforeSyncing(t *testing.T, events []sync.Progress, wantResync bool) {
	t.Helper()

	discoveryIdx, syncingIdx := -1, -1
	for i, event := range events {
		if event.Phase == sync.PhaseDiscovering && discoveryIdx == -1 {
			discoveryIdx = i
		}
		if event.Phase == sync.PhaseSyncing && syncingIdx == -1 {
			syncingIdx = i
		}
	}
	require.NotEqual(t, -1, discoveryIdx,
		"missing discovery progress event; events=%+v", events)
	require.NotEqual(t, -1, syncingIdx,
		"missing syncing progress event; events=%+v", events)
	assert.Less(t, discoveryIdx, syncingIdx,
		"discovery must be reported before syncing")
	assert.Equal(t, wantResync, events[discoveryIdx].Resync,
		"discovery progress resync flag")
	assert.Contains(t, events[discoveryIdx].Detail, "Discovering sessions")
}

func TestSyncEngineHashSkip(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "msg1").
		String()

	path := env.WriteClaudeSession(
		t, "test-proj", "hash-test.jsonl", content,
	)

	// First sync
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1 + 0, Synced: 1, Skipped: 0})

	// Verify file metadata was stored
	size, mtime, ok := env.DB.GetSessionFileInfo(t.Context(), "hash-test")
	require.True(t, ok, "file info not stored")
	require.NotZero(t, mtime, "mtime not stored")
	require.NotZero(t, size, "size not stored")

	// Second sync — unchanged content → skipped
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 0 + 1, Synced: 0, Skipped: 1})

	// Advance mtime explicitly; a same-size rewrite can share a clock tick.
	different := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "msg2").
		String()
	require.NoError(t, os.WriteFile(path, []byte(different), 0o644))
	setFileMtime(t, path, mtime+int64(time.Second))

	// Third sync — mtime changed → re-synced
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1 + 0, Synced: 1, Skipped: 0})
}

func TestSyncAllDedupesClaudeSourcesBySessionID(t *testing.T) {
	t.Parallel()
	liveDir := t.TempDir()
	archiveDir := t.TempDir()
	env := syncenv.Setup(t, WithClaudeDirs([]string{liveDir, archiveDir}))

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "same logical session").
		String()
	livePath := env.WriteSession(
		t, liveDir, filepath.Join("proj-live", "duplicate.jsonl"), content,
	)
	archivePath := env.WriteSession(
		t, archiveDir, filepath.Join("proj-archive", "duplicate.jsonl"), content,
	)
	older := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Second)
	require.NoError(t, os.Chtimes(archivePath, older, older))
	require.NoError(t, os.Chtimes(livePath, newer, newer))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	liveInfo, err := os.Stat(livePath)
	require.NoError(t, err)
	storedSize, storedMtime, ok := env.DB.GetSessionFileInfo(t.Context(), "duplicate")
	require.True(t, ok, "file info not stored")
	assert.Equal(t, liveInfo.Size(), storedSize)
	assert.Equal(t, liveInfo.ModTime().UnixNano(), storedMtime)

	touchedArchive := newer.Add(time.Second)
	require.NoError(t, os.Chtimes(archivePath, touchedArchive, touchedArchive))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        0,
		Skipped:       1,
	})
}

func TestSyncChangedPathFallbackDedupesClaudeSourcesBySessionID(t *testing.T) {
	t.Parallel()
	liveDir := t.TempDir()
	archiveDir := t.TempDir()
	env := syncenv.Setup(t, WithClaudeDirs([]string{liveDir, archiveDir}))

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "same logical fallback session").
		String()
	livePath := env.WriteSession(
		t, liveDir, filepath.Join("proj-live", "fallback-duplicate.jsonl"), content,
	)
	archivePath := env.WriteSession(
		t, archiveDir, filepath.Join("proj-archive", "fallback-duplicate.jsonl"), content,
	)
	older := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Second)
	require.NoError(t, os.Chtimes(archivePath, older, older))
	require.NoError(t, os.Chtimes(livePath, newer, newer))

	result, err := env.Engine.SyncChangedPathPlanContext(
		t.Context(), sync.ChangedPathPlan{
			FallbackProviders: []parser.AgentType{parser.AgentClaude},
		}, nil,
	)
	require.NoError(t, err)
	assert.Equal(t, 1, result.FilesDiscovered)
	assert.Equal(t, 1, result.FilesProcessed)
	assert.Equal(t, 1, result.Stats.Synced)
	assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "fallback-duplicate"))
}

func TestSyncAllClaudeDuplicateLiveGrowthBeatsUnchangedStoredArchive(t *testing.T) {
	t.Parallel()
	liveDir := t.TempDir()
	archiveDir := t.TempDir()
	env := syncenv.Setup(t, WithClaudeDirs([]string{liveDir, archiveDir}))

	initial := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "initial message").
		String()
	livePath := env.WriteSession(
		t, liveDir, filepath.Join("proj-live", "duplicate-grow.jsonl"), initial,
	)
	archivePath := env.WriteSession(
		t, archiveDir, filepath.Join("proj-archive", "duplicate-grow.jsonl"), initial,
	)
	older := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Second)
	require.NoError(t, os.Chtimes(livePath, older, older))
	require.NoError(t, os.Chtimes(archivePath, newer, newer))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	assert.Equal(t, archivePath, env.DB.GetSessionFilePath(t.Context(), "duplicate-grow"))

	f, err := os.OpenFile(livePath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.NewSessionBuilder().
		AddClaudeUser(tsZeroS5, "live follow-up").
		String())
	require.NoError(t, err)
	require.NoError(t, f.Close())

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "duplicate-grow"))
	assertMessageContent(t, env.DB, "duplicate-grow", "initial message", "live follow-up")
}

func TestSyncAllSinceClaudeDuplicateTouchedStaleDoesNotBeatPreferred(t *testing.T) {
	t.Parallel()
	liveDir := t.TempDir()
	archiveDir := t.TempDir()
	env := syncenv.Setup(t, WithClaudeDirs([]string{liveDir, archiveDir}))

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "same logical session").
		String()
	livePath := env.WriteSession(
		t, liveDir, filepath.Join("proj-live", "duplicate-since.jsonl"), content,
	)
	archivePath := env.WriteSession(
		t, archiveDir, filepath.Join("proj-archive", "duplicate-since.jsonl"), content,
	)
	baseTime := time.Now().Add(-3 * time.Hour)
	preferredTime := baseTime.Add(time.Hour)
	require.NoError(t, os.Chtimes(archivePath, baseTime, baseTime))
	require.NoError(t, os.Chtimes(livePath, preferredTime, preferredTime))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "duplicate-since"))

	cutoff := preferredTime.Add(time.Hour)
	touchedArchive := cutoff.Add(time.Minute)
	require.NoError(t, os.Chtimes(archivePath, touchedArchive, touchedArchive))

	stats := env.Engine.SyncAllSince(t.Context(), cutoff, nil)
	assert.Zero(t, stats.Synced, "stale duplicate must not be re-synced")
	assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "duplicate-since"))
	assertMessageContent(t, env.DB, "duplicate-since", "same logical session")
}

func TestSyncPathsClaudeDuplicateTouchedStaleDoesNotBeatPreferred(t *testing.T) {
	t.Parallel()
	liveDir := t.TempDir()
	archiveDir := t.TempDir()
	env := syncenv.Setup(t, WithClaudeDirs([]string{liveDir, archiveDir}))

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "same logical session").
		String()
	livePath := env.WriteSession(
		t, liveDir, filepath.Join("proj-live", "duplicate-watch.jsonl"), content,
	)
	archivePath := env.WriteSession(
		t, archiveDir, filepath.Join("proj-archive", "duplicate-watch.jsonl"), content,
	)
	older := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Second)
	require.NoError(t, os.Chtimes(archivePath, older, older))
	require.NoError(t, os.Chtimes(livePath, newer, newer))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "duplicate-watch"))

	touchedArchive := newer.Add(time.Second)
	require.NoError(t, os.Chtimes(archivePath, touchedArchive, touchedArchive))

	env.Engine.SyncPaths([]string{archivePath})
	assert.Zero(t, env.Engine.LastSyncStats().Synced,
		"stale watcher duplicate must not be re-synced")
	assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "duplicate-watch"))
	assertMessageContent(t, env.DB, "duplicate-watch", "same logical session")
}

func TestSyncAllClaudeDuplicatePathRewriterKeepsStoredPreferred(t *testing.T) {
	t.Parallel()
	liveDir := t.TempDir()
	archiveDir := t.TempDir()
	database := dbtest.OpenTestDB(t)
	rewriter := func(path string) string {
		return "host:" + path
	}
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {liveDir, archiveDir},
		},
		Machine:      "remote-host",
		IDPrefix:     "host~",
		PathRewriter: rewriter,
	})

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "same logical session").
		String()
	livePath := filepath.Join(liveDir, "proj-live", "duplicate-remote.jsonl")
	archivePath := filepath.Join(archiveDir, "proj-archive", "duplicate-remote.jsonl")
	dbtest.WriteTestFile(t, livePath, []byte(content))
	dbtest.WriteTestFile(t, archivePath, []byte(content))
	older := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := older.Add(time.Second)
	require.NoError(t, os.Chtimes(archivePath, older, older))
	require.NoError(t, os.Chtimes(livePath, newer, newer))

	syncenv.RunSyncAndAssert(t, engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})
	assert.Equal(t, rewriter(livePath), database.GetSessionFilePath(t.Context(), "host~duplicate-remote"))

	touchedArchive := newer.Add(time.Second)
	require.NoError(t, os.Chtimes(archivePath, touchedArchive, touchedArchive))

	syncenv.RunSyncAndAssert(t, engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        0,
		Skipped:       1,
	})
	assert.Equal(t, rewriter(livePath), database.GetSessionFilePath(t.Context(), "host~duplicate-remote"))
	assertMessageContent(t, database, "host~duplicate-remote", "same logical session")
}

func TestSyncEngineSkipCache(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	// Write malformed content that produces 0 valid messages
	path := env.WriteClaudeSession(
		t, "test-proj", "skip-test.jsonl",
		"not json at all\x00\x01",
	)

	// The deliberately malformed content yields one parser malformed
	// line, which the sync summary now surfaces per agent.
	malformed := sessionwrite.AnomalyStats{
		MalformedLinesByAgent: map[string]int{"claude": 1},
		MalformedLinesTotal:   1,
	}

	// First sync — file parsed (empty session stored)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1, Skipped: 0, Anomalies: malformed,
	})

	// Second sync — unchanged mtime, should be skipped
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 0 + 1, Synced: 0, Skipped: 1})

	// Touch file (change mtime) but keep same content
	touchTime := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, touchTime, touchTime))

	// Third sync — mtime changed → re-synced (harmless)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1 + 0, Synced: 1, Skipped: 0, Anomalies: malformed,
	})
}

func TestSyncEngineFileAppend(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	initial := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "first").
		String()

	path := env.WriteClaudeSession(
		t, "test-proj", "append-test.jsonl", initial,
	)

	// First sync
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1 + 0, Synced: 1, Skipped: 0})

	syncenv.AssertSessionMessageCount(t, env.DB, "append-test", 1)

	// Append a new message (changes size and hash)
	appended := initial + testjsonl.NewSessionBuilder().
		AddClaudeAssistant(tsZeroS5, "reply").
		String()

	os.WriteFile(path, []byte(appended), 0o644)

	// Re-sync — different size → re-synced
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1 + 0, Synced: 1, Skipped: 0})

	syncenv.AssertSessionMessageCount(t, env.DB, "append-test", 2)
}

// TestSyncSingleSessionReplacesContent verifies that an
// explicit SyncSingleSession replaces existing message
// content (same ordinals, different text).
func TestSyncSingleSessionReplacesContent(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	original := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "original question").
		AddClaudeAssistant(tsZeroS5, "original answer").
		String()

	path := env.WriteClaudeSession(
		t, "test-proj", "replace-test.jsonl", original,
	)

	env.Engine.SyncAll(t.Context(), nil)
	assertMessageContent(
		t, env.DB, "replace-test",
		"original question", "original answer",
	)

	// Rewrite the file with different content but same
	// number of messages (same ordinals 0 and 1).
	updated := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "updated question").
		AddClaudeAssistant(tsZeroS5, "updated answer").
		String()
	os.WriteFile(path, []byte(updated), 0o644)

	// SyncSingleSession should fully replace messages.
	err := env.Engine.SyncSingleSession(
		"replace-test",
	)
	require.NoError(t, err, "SyncSingleSession")

	assertMessageContent(
		t, env.DB, "replace-test",
		"updated question", "updated answer",
	)
}

func TestSyncSingleSessionHash(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "hello").
		AddClaudeAssistant(tsZeroS5, "hi").
		String()

	env.WriteClaudeSession(
		t, "test-proj", "single-hash.jsonl", content,
	)

	env.Engine.SyncAll(t.Context(), nil)
	env.AssertResyncRoundTrip(t, "single-hash")
}

func TestSyncSingleSessionHashCodex(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentCodex)

	uuid := "a1b2c3d4-1234-5678-9abc-def012345678"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Add tests").
		AddCodexMessage(syncenv.TsEarlyS5, "assistant", "Adding test coverage.").
		String()

	env.WriteCodexSession(
		t, filepath.Join("2024", "01", "15"),
		"rollout-20240115-"+uuid+".jsonl", content,
	)

	sessionID := "codex:" + uuid

	env.Engine.SyncAll(t.Context(), nil)
	env.AssertResyncRoundTrip(t, sessionID)
}

func TestSyncAllImportsCodexExec(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentCodex)

	uuid := "e5f6a7b8-5678-9012-cdef-123456789012"
	// Exec-originated sessions should be imported during the
	// normal bulk sync path.
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, uuid,
			"/home/user/code/api", "codex_exec",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "run ls").
		AddCodexMessage(syncenv.TsEarlyS5, "assistant", "done").
		String()

	env.WriteCodexSession(
		t, filepath.Join("2024", "01", "15"),
		"rollout-20240115-"+uuid+".jsonl", content,
	)

	env.Engine.SyncAll(t.Context(), nil)

	syncenv.AssertSessionState(
		t, env.DB, "codex:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "codex", sess.Agent, "agent = %q, want codex", sess.Agent)
		},
	)
}

func TestSyncAllImportsCodexExecFromLegacySkipCache(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentCodex)

	uuid := "f6a7b8c9-6789-0123-def0-234567890123"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, uuid,
			"/home/user/code/api", "codex_exec",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "run ls").
		AddCodexMessage(syncenv.TsEarlyS5, "assistant", "done").
		String()

	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "15"),
		"rollout-20240115-"+uuid+".jsonl", content,
	)
	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex session")

	require.NoError(t, env.DB.ReplaceSkippedFiles(t.Context(), map[string]int64{
		path: info.ModTime().UnixNano(),
	}), "seed skipped files")

	// Setup already built an engine, which ran the
	// codex exec migration against an empty skip cache and
	// flipped the flag to "done". Reset the flag so the new
	// engine below observes a legacy skip entry and scrubs
	// it, matching the production upgrade path.
	err = env.DB.SetSyncState(t.Context(),
		sync.CodexExecMigrationKey, "",
	)
	require.NoError(t, err, "reset migration flag")

	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude:   {env.ClaudeDir},
			parser.AgentCodex:    {env.CodexDir},
			parser.AgentCursor:   {env.CursorDir},
			parser.AgentGemini:   {env.GeminiDir},
			parser.AgentOpenCode: {env.OpencodeDir},
			parser.AgentIflow:    {env.IflowDir},
			parser.AgentAmp:      {env.AmpDir},
			parser.AgentPi:       {env.PiDir},
		},
		Machine: "local",
	})

	env.Engine.SyncAll(t.Context(), nil)

	syncenv.AssertSessionState(
		t, env.DB, "codex:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "codex", sess.Agent, "agent = %q, want codex", sess.Agent)
		},
	)
}

// TestCodexExecMigrationIdempotent verifies that once the
// codex exec skip cache migration has run, subsequent engine
// starts do not re-scan or remove entries — even those that
// point at codex_exec files, which legitimately get cached
// post-migration when the parser fails on them. The flag in
// pg_sync_state is the gate; without it a broken exec file
// would be reopened on every startup.
func TestCodexExecMigrationIdempotent(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Setup already built an engine that set the
	// migration flag against an empty skip cache. Write a
	// codex exec file and seed it into the skip cache to
	// mimic a fresh parse-error cache entry made by a
	// post-migration sync.
	uuid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, uuid,
			"/home/user/code/api", "codex_exec",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "run ls").
		String()

	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "15"),
		"rollout-20240115-"+uuid+".jsonl", content,
	)
	info, err := os.Stat(path)
	require.NoError(t, err, "stat codex session")
	cacheKey := fmt.Sprintf(
		"%s?agent=codex?source_hash=%x",
		path,
		sha256.Sum256([]byte(content)),
	)

	require.NoError(t, env.DB.ReplaceSkippedFiles(t.Context(), map[string]int64{
		cacheKey: info.ModTime().UnixNano(),
	}), "seed skipped files")

	// Rebuild the engine without resetting the migration
	// flag. The migration must be a no-op: the seeded entry
	// stays in the DB and the engine respects it on sync.
	env.Engine = sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude:   {env.ClaudeDir},
			parser.AgentCodex:    {env.CodexDir},
			parser.AgentCursor:   {env.CursorDir},
			parser.AgentGemini:   {env.GeminiDir},
			parser.AgentOpenCode: {env.OpencodeDir},
			parser.AgentIflow:    {env.IflowDir},
			parser.AgentAmp:      {env.AmpDir},
			parser.AgentPi:       {env.PiDir},
		},
		Machine: "local",
	})

	env.Engine.SyncAll(t.Context(), nil)

	loaded, err := env.DB.LoadSkippedFiles(t.Context())
	require.NoError(t, err, "load skipped files")
	_, ok := loaded[cacheKey]
	require.True(t, ok,
		"post-migration skip entry for %s was cleared; migration must be idempotent",
		path,
	)
}

func TestSyncEngineTombstoneClearOnMtimeChange(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	// Write something that produces 0 messages but parses OK
	path := env.WriteClaudeSession(
		t, "test-proj", "tombstone-clear.jsonl", "garbage\n",
	)

	// First sync
	env.Engine.SyncAll(t.Context(), nil)

	// Replace with valid content
	valid := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "hello").
		AddClaudeAssistant(tsZeroS5, "hi").
		String()

	os.WriteFile(path, []byte(valid), 0o644)

	// Re-sync — content changed (different size) → re-synced
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1 + 0, Synced: 1, Skipped: 0})

	syncenv.AssertSessionMessageCount(t, env.DB, "tombstone-clear", 2)
}

func TestSyncSingleSessionProjectFallback(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	// 1. Create a session in a directory "default-proj"
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "hello").
		String()

	env.WriteClaudeSession(
		t, "default-proj", "fallback-test.jsonl", content,
	)

	// 2. Initial sync - should get "default-proj"
	env.Engine.SyncAll(t.Context(), nil)

	assertSessionProject(t, env.DB, "fallback-test", "default_proj")

	// 3. Manually update project to "custom_proj"
	// This simulates a user override we want to preserve
	env.UpdateSessionProject(t, "fallback-test", "custom_proj")

	assertSessionProject(t, env.DB, "fallback-test", "custom_proj")

	// 4. SyncSingleSession should NOT revert to "default_proj"
	err := env.Engine.SyncSingleSession("fallback-test")
	require.NoError(t, err, "SyncSingleSession")

	assertSessionProject(t, env.DB, "fallback-test", "custom_proj")

	// Case A: Empty project -> should fall back to directory
	env.UpdateSessionProject(t, "fallback-test", "")

	err = env.Engine.SyncSingleSession("fallback-test")
	require.NoError(t, err, "SyncSingleSession (empty)")

	assertSessionProject(t, env.DB, "fallback-test", "default_proj")

	// Case B: Bad project -> should fall back to directory
	env.UpdateSessionProject(t, "fallback-test", "_Users_alice_bad")

	err = env.Engine.SyncSingleSession("fallback-test")
	require.NoError(t, err, "SyncSingleSession (bad)")

	assertSessionProject(t, env.DB, "fallback-test", "default_proj")
}

func TestSyncEngineNoTrailingNewline(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Hello").
		StringNoTrailingNewline()

	env.WriteClaudeSession(
		t, "test-proj", "no-newline.jsonl", content,
	)

	// Sync should succeed
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1 + 0, Synced: 1, Skipped: 0})

	syncenv.AssertSessionMessageCount(t, env.DB, "no-newline", 1)
}

func TestSyncPathsClaude(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Hello").
		String()
	untouchedContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Untouched").
		String()

	path := env.WriteClaudeSession(
		t, "test-proj", "paths-test.jsonl", content,
	)
	env.WriteClaudeSession(
		t, "test-proj", "paths-untouched.jsonl", untouchedContent,
	)

	// Initial full sync
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2 + 0, Synced: 2, Skipped: 0})

	syncenv.AssertSessionMessageCount(t, env.DB, "paths-test", 1)
	syncenv.AssertSessionMessageCount(t, env.DB, "paths-untouched", 1)

	// Append a message (changes size and hash)
	appended := content + testjsonl.NewSessionBuilder().
		AddClaudeAssistant(tsZeroS5, "reply").
		String()
	os.WriteFile(path, []byte(appended), 0o644)

	// SyncPaths with just the changed file
	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionMessageCount(t, env.DB, "paths-test", 2)
	syncenv.AssertSessionMessageCount(t, env.DB, "paths-untouched", 1)
}

func TestSyncPathsCodex(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	uuid := "c3d4e5f6-3456-7890-abcd-ef1234567890"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, uuid,
			"/home/user/code/api", "user",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Add tests").
		String()

	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "15"),
		"rollout-20240115-"+uuid+".jsonl", content,
	)

	// SyncPaths should process this Codex file
	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionState(
		t, env.DB, "codex:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "codex", sess.Agent, "agent = %q, want codex", sess.Agent)
		},
	)
}

func TestSyncPathsClaudeLegacyFlatAgentFiles(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Claude Code 2.0 warmup-only flat agent file is skipped.
	warmupPath := env.WriteClaudeSession(
		t, "proj", "agent-warmup.jsonl",
		`{"parentUuid":null,"isSidechain":true,"sessionId":"parent-1","agentId":"warmup","type":"user","message":{"role":"user","content":"Warmup"},"uuid":"u1","timestamp":"2026-01-01T00:00:00Z"}`+"\n"+
			`{"parentUuid":"u1","isSidechain":true,"sessionId":"parent-1","agentId":"warmup","type":"assistant","message":{"role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"I'm ready to help you explore this codebase."}],"usage":{"input_tokens":3,"output_tokens":12}},"uuid":"a1","timestamp":"2026-01-01T00:00:01Z"}`+"\n",
	)
	// Real Claude Code 2.0 flat subagent file is archived and linked to its parent.
	subagentPath := env.WriteClaudeSession(
		t, "proj", "agent-abc.jsonl",
		`{"parentUuid":null,"isSidechain":true,"sessionId":"parent-1","agentId":"abc","type":"user","message":{"role":"user","content":"Inspect auth middleware"},"uuid":"u2","timestamp":"2026-01-01T00:01:00Z"}`+"\n"+
			`{"parentUuid":"u2","isSidechain":true,"sessionId":"parent-1","agentId":"abc","type":"assistant","message":{"role":"assistant","model":"claude-sonnet-4-5-20250929","content":[{"type":"text","text":"Checked middleware."}],"usage":{"input_tokens":120,"output_tokens":45}},"uuid":"a2","timestamp":"2026-01-01T00:01:05Z"}`+"\n",
	)

	env.Engine.SyncPaths([]string{warmupPath, subagentPath})

	warmupSess, _ := env.DB.GetSession(t.Context(), "agent-warmup")
	assert.Nil(t, warmupSess, "warmup-only agent-* file should be excluded")

	sess, err := env.DB.GetSession(t.Context(), "agent-abc")
	require.NoError(t, err)
	require.NotNil(t, sess, "real Claude Code 2.0 agent-* subagent should be archived")
	require.NotNil(t, sess.ParentSessionID)
	assert.Equal(t, "parent-1", *sess.ParentSessionID)
	assert.Equal(t, "subagent", sess.RelationshipType)
	assert.Equal(t, 45, sess.TotalOutputTokens)
}

func TestSyncEngineCodexNoTrailingNewline(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	uuid := "b2c3d4e5-2345-6789-0abc-def123456789"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Hello").
		StringNoTrailingNewline()

	env.WriteCodexSession(
		t, filepath.Join("2024", "01", "15"),
		"rollout-20240115-"+uuid+".jsonl", content,
	)

	// Sync should succeed
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1 + 0, Synced: 1, Skipped: 0})

	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 1)
}

func TestSyncPathsTrailingSlashDirs(t *testing.T) {
	t.Parallel()
	// Dirs with trailing slashes should still work after
	// filepath.Clean normalisation in IsUnder.
	claudeDir := t.TempDir() + "/"
	codexDir := t.TempDir() + "/"
	env := syncenv.Setup(t, WithClaudeDirs([]string{claudeDir}), WithCodexDirs([]string{codexDir}))

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Hello").
		String()

	claudePath := filepath.Join(
		claudeDir, "proj", "trailing.jsonl",
	)
	dbtest.WriteTestFile(t, claudePath, []byte(content))

	env.Engine.SyncPaths([]string{claudePath})

	syncenv.AssertSessionMessageCount(t, env.DB, "trailing", 1)
}

func TestSyncPathsGemini(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	sessionID := "gem-test-uuid"
	hash := "abcdef1234567890"
	content := testjsonl.GeminiSessionJSON(
		sessionID, hash, syncenv.TsEarly, syncenv.TsEarlyS5,
		[]map[string]any{
			testjsonl.GeminiUserMsg(
				"m1", syncenv.TsEarly, "Hello Gemini",
			),
			testjsonl.GeminiAssistantMsg(
				"m2", syncenv.TsEarlyS5, "Hi there!", nil,
			),
		},
	)

	path := env.WriteGeminiSession(
		t,
		filepath.Join(
			"tmp", hash, "chats",
			"session-001.json",
		),
		content,
	)

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionState(
		t, env.DB, "gemini:"+sessionID,
		func(sess *db.Session) {
			assert.Equal(t, "gemini", sess.Agent, "agent = %q, want gemini", sess.Agent)
		},
	)
	syncenv.AssertSessionMessageCount(t, env.DB, "gemini:"+sessionID, 2)
}

func TestSyncPathsGeminiJSONL(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	sessionID := "gem-test-jsonl"
	hash := "abcdef1234567890"
	content := strings.Join([]string{
		`{"sessionId":"gem-test-jsonl","projectHash":"abcdef1234567890","startTime":"` + syncenv.TsEarly + `","lastUpdated":"` + syncenv.TsEarly + `","kind":"main"}`,
		`{"id":"m1","timestamp":"` + syncenv.TsEarly + `","type":"user","content":[{"text":"Hello Gemini"}]}`,
		`{"$set":{"lastUpdated":"` + syncenv.TsEarlyS5 + `"}}`,
		`{"id":"m2","timestamp":"` + syncenv.TsEarlyS5 + `","type":"gemini","content":"Hi there!","model":"gemini-3.1-pro-preview","tokens":{"input":10,"output":5,"cached":0}}`,
	}, "\n")

	path := env.WriteGeminiSession(
		t,
		filepath.Join(
			"tmp", hash, "chats",
			"session-001.jsonl",
		),
		content,
	)

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionState(
		t, env.DB, "gemini:"+sessionID,
		func(sess *db.Session) {
			assert.Equal(t, "gemini", sess.Agent, "agent = %q, want gemini", sess.Agent)
		},
	)
	syncenv.AssertSessionMessageCount(t, env.DB, "gemini:"+sessionID, 2)
}

func TestReconcileGeminiMissingSessionIDDoesNotBlockHealthySources(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentGemini)
	hash := "abcdef1234567890"
	damagedPath := env.WriteGeminiSession(
		t,
		filepath.Join(
			"tmp", hash, "chats",
			"session-missing-id.jsonl",
		),
		strings.Join([]string{
			`{"sessionId":"reconcile-damaged","projectHash":"` + hash + `","startTime":"` + syncenv.TsEarly + `","lastUpdated":"` + syncenv.TsEarlyS5 + `","kind":"main"}`,
			`{"id":"m1","timestamp":"` + syncenv.TsEarly + `","type":"user","content":[{"text":"archived prompt"}]}`,
		}, "\n"),
	)
	initial := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, initial.Failed)
	syncenv.AssertSessionMessageCount(t, env.DB, "gemini:reconcile-damaged", 1)

	require.NoError(t, os.WriteFile(
		damagedPath,
		[]byte(strings.Join([]string{
			`{"id":"m1","timestamp":"` + syncenv.TsEarly + `","type":"user","content":[{"text":"orphaned prompt"}]}`,
			`{"id":"m2","timestamp":"` + syncenv.TsEarlyS5 + `","type":"gemini","content":"orphaned reply"}`,
		}, "\n")),
		0o600,
	))
	validPath := env.WriteGeminiSession(
		t,
		filepath.Join(
			"tmp", hash, "chats",
			"session-valid.jsonl",
		),
		strings.Join([]string{
			`{"sessionId":"reconcile-valid","projectHash":"` + hash + `","startTime":"` + syncenv.TsEarly + `","lastUpdated":"` + syncenv.TsEarlyS5 + `","kind":"main"}`,
			`{"id":"m1","timestamp":"` + syncenv.TsEarly + `","type":"user","content":[{"text":"healthy prompt"}]}`,
		}, "\n"),
	)

	reconcile := func() {
		t.Helper()
		err := env.Engine.ReconcileWatchRoots(
			t.Context(), []string{env.GeminiDir}, false,
		)
		require.NoError(t, err)
		result := env.Engine.LastReconciliationResult()
		assert.True(t, result.Complete)
		assert.Zero(t, result.ProviderFailures)
	}

	reconcile()
	syncenv.AssertSessionMessageCount(t, env.DB, "gemini:reconcile-valid", 1)
	syncenv.AssertSessionMessageCount(t, env.DB, "gemini:reconcile-damaged", 1)

	reconcile()
	syncenv.AssertSessionMessageCount(t, env.DB, "gemini:reconcile-damaged", 1)
	assert.FileExists(t, damagedPath)
	assert.FileExists(t, validPath)
}

func TestSyncPathsGeminiProjectMetadataEventRefreshesProject(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	sessionID := "gem-project-refresh"
	projectsPath := filepath.Join(env.GeminiDir, "projects.json")
	writeProject := func(name string) {
		t.Helper()
		require.NoError(t, os.WriteFile(
			projectsPath,
			fmt.Appendf(nil,
				`{"projects":{"/Users/alice/code/%s":"alias"}}`,
				name,
			),
			0o644,
		), "write projects")
	}
	writeProject("one")
	path := env.WriteGeminiSession(
		t,
		filepath.Join(
			"tmp", "alias", "chats",
			"session-001.json",
		),
		testjsonl.GeminiSessionJSON(
			sessionID, "alias", syncenv.TsEarly, syncenv.TsEarlyS5,
			[]map[string]any{
				testjsonl.GeminiUserMsg(
					"m1", syncenv.TsEarly, "Hello Gemini",
				),
				testjsonl.GeminiAssistantMsg(
					"m2", syncenv.TsEarlyS5, "Hi there!", nil,
				),
			},
		),
	)

	env.Engine.SyncPaths([]string{path})
	syncenv.AssertSessionState(
		t, env.DB, "gemini:"+sessionID,
		func(sess *db.Session) {
			assert.Equal(t, "one", sess.Project)
		},
	)

	info, err := os.Stat(path)
	require.NoError(t, err, "stat gemini session")
	env.Engine.InjectSkipCache(map[string]int64{
		path: info.ModTime().UnixNano(),
	})

	writeProject("two")
	env.Engine.SyncPaths([]string{projectsPath})

	syncenv.AssertSessionState(
		t, env.DB, "gemini:"+sessionID,
		func(sess *db.Session) {
			assert.Equal(t, "two", sess.Project)
		},
	)

	writeProject("three")
	env.Engine.SyncPaths([]string{path, projectsPath})

	syncenv.AssertSessionState(
		t, env.DB, "gemini:"+sessionID,
		func(sess *db.Session) {
			assert.Equal(t, "three", sess.Project)
		},
	)

	writeProject("four")
	env.Engine.SyncPaths([]string{projectsPath, path})

	syncenv.AssertSessionState(
		t, env.DB, "gemini:"+sessionID,
		func(sess *db.Session) {
			assert.Equal(t, "four", sess.Project)
		},
	)

	require.NoError(t, os.Remove(projectsPath), "remove projects")
	env.Engine.SyncPaths([]string{projectsPath})

	syncenv.AssertSessionState(
		t, env.DB, "gemini:"+sessionID,
		func(sess *db.Session) {
			assert.Equal(t, "alias", sess.Project)
		},
	)
}

func TestSyncAllGeminiProjectMetadataChangeReparsesProject(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	env.WriteGeminiSession(t, filepath.Join("tmp", "shop", "chats", "session-001.json"),
		testjsonl.GeminiSessionJSON("shop", "shop", syncenv.TsEarly, syncenv.TsEarlyS5, []map[string]any{
			testjsonl.GeminiUserMsg("m1", syncenv.TsEarly, "Check inventory"),
		}),
	)

	// The folder becomes known and then moves, without any edits to the chat.
	for _, cwd := range []string{"", "/projects/shop", "/work/shop"} {
		if cwd != "" {
			data := fmt.Appendf(nil, `{"projects":{%q:"shop"}}`, cwd)
			require.NoError(t, os.WriteFile(filepath.Join(env.GeminiDir, "projects.json"), data, 0o600))
		}
		env.Engine.SyncAll(t.Context(), nil)
		syncenv.AssertSessionState(t, env.DB, "gemini:shop", func(sess *db.Session) {
			assert.Equal(t, "shop", sess.Project)
			assert.Equal(t, cwd, sess.Cwd)
		})
	}
	require.NoError(t, os.Remove(filepath.Join(env.GeminiDir, "projects.json")))
	env.WriteGeminiSession(t, filepath.Join("tmp", "shop", "chats", "session-001.json"),
		testjsonl.GeminiSessionJSON("shop", "shop", syncenv.TsEarly, syncenv.TsEarlyS5, []map[string]any{
			testjsonl.GeminiUserMsg("m1", syncenv.TsEarly, "Check inventory again"),
		}),
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionState(t, env.DB, "gemini:shop", func(sess *db.Session) {
		assert.Equal(t, "/work/shop", sess.Cwd)
		assert.Equal(t, "Check inventory again", *sess.FirstMessage)
	})
}

func TestSyncPathsCodexAcceptsFlatArchived(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	uuid := "d4e5f6a7-4567-8901-bcde-f12345678901"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, uuid,
			"/home/user/code/api", "user",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Add tests").
		String()

	path := env.WriteSession(
		t, env.CodexDir,
		"rollout-flat-"+uuid+".jsonl", content,
	)

	env.Engine.SyncPaths([]string{path})

	sess, err := env.DB.GetSession(
		t.Context(), "codex:"+uuid,
	)
	require.NoError(t, err, "GetSession")
	require.NotNil(t, sess, "expected flat archived Codex session to sync")
	assert.Equal(t, path, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid))
}

func TestSyncPathsCodexPrefersLivePathOverArchived(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	uuid := "e5f6a7b8-5678-9012-cdef-234567890123"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, uuid,
			"/home/user/code/api", "user",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Dedupe me").
		String()

	livePath := env.WriteCodexSession(
		t,
		filepath.Join("2026", "05", "04"),
		"rollout-2026-05-04T02-10-04-"+uuid+".jsonl",
		content,
	)
	archivedPath := env.WriteSession(
		t, env.CodexDir,
		"rollout-2026-05-04T14-31-58-"+uuid+".jsonl",
		content,
	)

	env.Engine.SyncAll(t.Context(), nil)

	sess, err := env.DB.GetSession(
		t.Context(), "codex:"+uuid,
	)
	require.NoError(t, err, "GetSession")
	require.NotNil(t, sess, "expected Codex session to sync")
	assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid))
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 1)
	_ = archivedPath
}

func TestSyncAllSinceCodexKeepsChangedArchivedDuplicate(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	uuid := "f6a7b8c9-6789-0123-def0-345678901234"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, uuid,
			"/home/user/code/api", "user",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Sync changed archive").
		String()

	livePath := env.WriteCodexSession(
		t,
		filepath.Join("2026", "05", "04"),
		"rollout-2026-05-04T02-10-04-"+uuid+".jsonl",
		content,
	)
	archivedPath := env.WriteSession(
		t, env.CodexDir,
		"rollout-2026-05-04T14-31-58-"+uuid+".jsonl",
		content,
	)

	oldTime := time.Now().Add(-2 * time.Hour)
	newTime := time.Now().Add(-30 * time.Minute)
	cutoff := time.Now().Add(-1 * time.Hour)
	require.NoError(t, os.Chtimes(livePath, oldTime, oldTime), "chtimes live")
	require.NoError(t, os.Chtimes(archivedPath, newTime, newTime), "chtimes archived")

	stats := env.Engine.SyncAllSince(t.Context(), cutoff, nil)
	require.Equal(t, 1, stats.Synced, "SyncAllSince synced = %d, want 1", stats.Synced)

	sess, err := env.DB.GetSession(
		t.Context(), "codex:"+uuid,
	)
	require.NoError(t, err, "GetSession")
	require.NotNil(t, sess, "expected archived Codex session to sync")
	assert.Equal(t, archivedPath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid))
}

func TestSyncAllSinceCodexRefreshesSessionNameFromIndex(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, uuid,
			"/home/user/code/api", "user",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Rename me").
		String()
	path := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
		content,
	)

	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Original title","updated_at":"2026-06-11T17:34:20Z"}`+"\n",
		uuid,
	), 0o644))
	initialTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(path, initialTime, initialTime), "chtimes initial session")
	require.NoError(t, os.Chtimes(indexPath, initialTime, initialTime), "chtimes initial index")

	env.Engine.SyncAll(t.Context(), nil)
	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "expected Codex session to sync")
	if assert.NotNil(t, sess.SessionName, "expected session_name to be imported") {
		assert.Equal(t, "Original title", *sess.SessionName)
	}

	cutoff := time.Now().Add(-1 * time.Hour)
	newIndexTime := time.Now().Add(-30 * time.Minute)
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Renamed title","updated_at":"2026-06-11T18:00:00Z"}`+"\n",
		uuid,
	), 0o644))
	require.NoError(t, os.Chtimes(indexPath, newIndexTime, newIndexTime), "chtimes index")

	stats := env.Engine.SyncAllSince(t.Context(), cutoff, nil)
	require.Equal(t, 1, stats.Synced, "SyncAllSince synced = %d, want 1", stats.Synced)

	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after rename")
	require.NotNil(t, sess, "expected renamed Codex session to remain")
	if assert.NotNil(t, sess.SessionName, "expected renamed session_name") {
		assert.Equal(t, "Renamed title", *sess.SessionName)
	}
}

// TestSyncAllSinceCodexIndexRenameBelowStoredMtimeRefreshesName covers the
// quick-sync sibling of the incremental masking race: a title-only index rename
// whose mtime lands at/after the cutoff but at or below the stored (index-folded)
// file_mtime must still refresh the session_name. CodexIndexNeedsRefreshSince
// must compare the title directly instead of gating on indexMtime > storedMtime.
func TestSyncAllSinceCodexIndexRenameBelowStoredMtimeRefreshesName(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Rename me").
		String()
	path := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
		content,
	)

	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Original title","updated_at":"2026-06-11T17:34:20Z"}`+"\n",
		uuid,
	), 0o644))

	// Transcript is well before the cutoff; the index is newer, so the initial
	// parse stores the high index mtime as the effective file_mtime.
	transcriptTime := time.Now().Add(-3 * time.Hour)
	highIndexTime := time.Now().Add(-30 * time.Minute)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime), "chtimes initial session")
	require.NoError(t, os.Chtimes(indexPath, highIndexTime, highIndexTime), "chtimes initial index")

	env.Engine.SyncAll(t.Context(), nil)
	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "expected Codex session to sync")
	require.NotNil(t, sess.SessionName, "expected session_name to be imported")
	require.Equal(t, "Original title", *sess.SessionName)
	require.NotNil(t, sess.FileMtime, "expected stored file_mtime")
	require.Equal(t, highIndexTime.UnixNano(), *sess.FileMtime,
		"expected stored file_mtime to fold in the higher index mtime")

	// Rename the index with an mtime that is after the cutoff but BELOW the
	// stored file_mtime. The old indexMtime > storedMtime gate would filter this
	// out of the quick sync, stranding the stale title.
	cutoff := time.Now().Add(-1 * time.Hour)
	lowIndexTime := time.Now().Add(-45 * time.Minute)
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Renamed title","updated_at":"2026-06-11T18:00:00Z"}`+"\n",
		uuid,
	), 0o644))
	require.NoError(t, os.Chtimes(indexPath, lowIndexTime, lowIndexTime), "chtimes renamed index")

	stats := env.Engine.SyncAllSince(t.Context(), cutoff, nil)
	require.Equal(t, 1, stats.Synced, "SyncAllSince synced = %d, want 1", stats.Synced)

	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after rename")
	require.NotNil(t, sess, "expected renamed Codex session to remain")
	if assert.NotNil(t, sess.SessionName, "expected renamed session_name") {
		assert.Equal(t, "Renamed title", *sess.SessionName)
	}
}

// TestSyncAllSkipsUnchangedTitledCodexSessionAfterIndexRemoval replays the
// Codex-upgrade scenario behind the eternal reparse loop: a session gains a
// title while session_index.jsonl exists, then a newer Codex release stops
// writing the index file. The next full sync of the untouched transcript must
// skip even though removing the newer index regresses the effective mtime;
// treating that regression as stale force-replaced every titled session and
// cleared its stored title.
func TestSyncAllSkipsUnchangedTitledCodexSessionAfterIndexRemoval(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e2"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Keep my title").
		String()
	path := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
		content,
	)

	// The index is newer than the transcript, so its mtime becomes the stored
	// effective watermark. Removing it later regresses the effective mtime to
	// the untouched transcript mtime.
	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Sticky title","updated_at":"2026-06-11T12:50:00Z"}`+"\n",
		uuid,
	), 0o644))
	transcriptTime := time.Now().Add(-2 * time.Hour)
	indexTime := transcriptTime.Add(time.Hour)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime))
	require.NoError(t, os.Chtimes(indexPath, indexTime, indexTime))

	env.Engine.SyncAll(t.Context(), nil)
	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "expected Codex session to sync")
	require.NotNil(t, sess.SessionName, "expected session_name to be imported")
	require.Equal(t, "Sticky title", *sess.SessionName)

	// A Codex upgrade removes session_index.jsonl; the transcript is untouched.
	require.NoError(t, os.Remove(indexPath))

	stats := env.Engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 0, stats.Synced,
		"an unchanged titled session must skip once the index is gone")

	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after index removal")
	require.NotNil(t, sess, "expected Codex session to remain")
	if assert.NotNil(t, sess.SessionName, "stored title must survive the skip") {
		assert.Equal(t, "Sticky title", *sess.SessionName)
	}
}

func TestCodexRequiredReparseWithoutIndexPreservesStoredTitle(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		wantReparse bool
		resync      func(
			t *testing.T, env *syncenv.Env, sessionID, indexPath string,
		)
	}{
		{
			name: "removed index through SyncPaths",
			resync: func(
				t *testing.T, env *syncenv.Env, _, indexPath string,
			) {
				t.Helper()
				require.NoError(t, env.Engine.SyncPathsContext(
					t.Context(), []string{indexPath},
				))
			},
		},
		{
			name:        "stale data version",
			wantReparse: true,
			resync: func(
				t *testing.T, env *syncenv.Env, sessionID, _ string,
			) {
				t.Helper()

				require.Greater(t, db.CurrentDataVersion(), 1)
				require.NoError(t, env.DB.SetSessionDataVersion(t.Context(),
					sessionID, db.CurrentDataVersion()-1,
				))
				stats := env.Engine.SyncAll(t.Context(), nil)
				require.Equal(t, 1, stats.Synced,
					"stale data version must force a full reparse")
			},
		},
		{
			name:        "ResyncAll rebuild",
			wantReparse: true,
			resync: func(
				t *testing.T, env *syncenv.Env, _, _ string,
			) {
				t.Helper()
				stats := env.Engine.ResyncAll(t.Context(), nil)
				require.False(t, stats.Aborted, "ResyncAll aborted: %v", stats.Warnings)
				require.Equal(t, 1, stats.Synced)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			codexDir := filepath.Join(root, "sessions")
			require.NoError(t, os.MkdirAll(codexDir, 0o755))
			env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

			uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e4"
			sessionID := "codex:" + uuid
			content := testjsonl.NewSessionBuilder().
				AddCodexMeta(syncenv.TsEarly, uuid, "/repo", "user").
				AddCodexMessage(syncenv.TsEarlyS1, "user", "Keep my title").
				String()
			path := env.WriteCodexSession(
				t,
				filepath.Join("2026", "06", "11"),
				"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
				content,
			)

			indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
			require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
				`{"id":"%s","thread_name":"Sticky title"}`+"\n", uuid,
			), 0o644))
			transcriptTime := time.Now().Add(-2 * time.Hour)
			indexTime := transcriptTime.Add(time.Hour)
			require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime))
			require.NoError(t, os.Chtimes(indexPath, indexTime, indexTime))

			first := env.Engine.SyncAll(t.Context(), nil)
			require.Equal(t, 1, first.Synced)
			sess, err := env.DB.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, sess)
			require.NotNil(t, sess.SessionName)
			require.Equal(t, "Sticky title", *sess.SessionName)
			require.NotNil(t, sess.FileMtime)
			require.Equal(t, indexTime.UnixNano(), *sess.FileMtime)

			require.NoError(t, os.Remove(indexPath))
			tt.resync(t, env, sessionID, indexPath)

			sess, err = env.DB.GetSessionFull(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotNil(t, sess)
			if assert.NotNil(t, sess.SessionName,
				"a missing index entry must not erase the stored title") {
				assert.Equal(t, "Sticky title", *sess.SessionName)
			}
			require.NotNil(t, sess.FileMtime)
			if tt.wantReparse {
				assert.Equal(t, transcriptTime.UnixNano(), *sess.FileMtime,
					"the transcript must have been reparsed and persisted")
			} else {
				assert.Equal(t, indexTime.UnixNano(), *sess.FileMtime,
					"the removed-index event may leave an unchanged transcript skipped")
			}
			assert.Equal(t, db.CurrentDataVersion(), sess.DataVersion)
		})
	}
}

func TestCodexExplicitBlankIndexTitleClearsStoredTitle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e3"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/repo", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Clear my title").
		String()
	path := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
		content,
	)
	transcriptTime := time.Now().Add(-3 * time.Hour)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime))

	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	writeIndex := func(title string, mtime time.Time) {
		t.Helper()
		require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
			`{"id":"%s","thread_name":"%s","updated_at":"2026-06-11T12:50:00Z"}`+"\n",
			uuid, title,
		), 0o644))
		require.NoError(t, os.Chtimes(indexPath, mtime, mtime))
		codex.EvictCodexSessionIndex(indexPath)
	}

	writeIndex("Stored title", transcriptTime.Add(time.Hour))
	first := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, first.Synced)
	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	if assert.NotNil(t, sess.SessionName) {
		assert.Equal(t, "Stored title", *sess.SessionName)
	}

	writeIndex("", transcriptTime.Add(2*time.Hour))
	second := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, second.Synced,
		"an explicit blank index title must trigger a refresh")
	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Nil(t, sess.SessionName, "the stored title must be cleared")

	// Rebuilds parse into a fresh database and seed absent titles from the old
	// archive. Prove that an explicitly present blank still bypasses that carry
	// forward instead of resurrecting the archived title.
	writeIndex("Stored title", transcriptTime.Add(3*time.Hour))
	restored := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, restored.Synced)
	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotNil(t, sess.SessionName)
	require.Equal(t, "Stored title", *sess.SessionName)

	writeIndex("", transcriptTime.Add(4*time.Hour))
	rebuilt := env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, rebuilt.Aborted, "ResyncAll aborted: %v", rebuilt.Warnings)
	require.Equal(t, 1, rebuilt.Synced)
	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Nil(t, sess.SessionName,
		"an explicit blank title must clear through a fresh-database rebuild")
}

func TestSyncAllWarmGateCodexIndexSameStatRenameRefreshesName(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("NTFS Chtimes restores ChangeTime with mtime")
	}

	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/tmp/project", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Rename me").
		String()
	path := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
		content,
	)

	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	indexLine := func(title string) []byte {
		return fmt.Appendf(nil,
			`{"id":"%s","thread_name":"%s","updated_at":"2026-06-11T17:34:20Z"}`+"\n",
			uuid, title,
		)
	}
	originalIndex := indexLine("Title Alpha")
	renamedIndex := indexLine("Title Bravo")
	require.Len(t, renamedIndex, len(originalIndex),
		"fixture must preserve the index size")
	require.NoError(t, os.WriteFile(indexPath, originalIndex, 0o644))

	transcriptTime := time.Now().Add(-30 * time.Minute)
	indexTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime))
	require.NoError(t, os.Chtimes(indexPath, indexTime, indexTime))

	first := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, first.Synced)
	second := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 0, second.Synced, "second pass must warm source trust")

	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotNil(t, sess.SessionName)
	require.Equal(t, "Title Alpha", *sess.SessionName)
	require.NotNil(t, sess.FileMtime)
	require.Equal(t, transcriptTime.UnixNano(), *sess.FileMtime,
		"transcript mtime must remain the stored watermark")

	// Simulate a missed watcher event: rewrite only the sidecar while restoring
	// its lower mtime and preserving its size. The full sync must still reload
	// the index and repair the persisted title.
	require.NoError(t, os.WriteFile(indexPath, renamedIndex, 0o644))
	require.NoError(t, os.Chtimes(indexPath, indexTime, indexTime))

	third := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, third.Synced,
		"same-stat title rewrite must bypass warm source trust")
	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotNil(t, sess.SessionName)
	assert.Equal(t, "Title Bravo", *sess.SessionName)
}

func TestSyncAllSinceCodexIndexRefreshOnlySyncsRenamedSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	renamedUUID := "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	unchangedUUID := "019eb791-cf7d-75c1-8439-9ed74c1229e2"
	renamedContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, renamedUUID,
			"/home/user/code/api", "user",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Rename me").
		String()
	unchangedContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, unchangedUUID,
			"/home/user/code/api", "user",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Leave me").
		String()
	renamedPath := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+renamedUUID+".jsonl",
		renamedContent,
	)
	unchangedPath := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-45-06-"+unchangedUUID+".jsonl",
		unchangedContent,
	)

	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Original renamed title","updated_at":"2026-06-11T17:34:20Z"}`+"\n"+
			`{"id":"%s","thread_name":"Unchanged title","updated_at":"2026-06-11T17:35:20Z"}`+"\n",
		renamedUUID, unchangedUUID,
	), 0o644))
	initialTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(renamedPath, initialTime, initialTime), "chtimes initial renamed")
	require.NoError(t, os.Chtimes(unchangedPath, initialTime, initialTime), "chtimes initial unchanged")
	require.NoError(t, os.Chtimes(indexPath, initialTime, initialTime), "chtimes initial index")

	env.Engine.SyncAll(t.Context(), nil)
	unchangedBefore, err := env.DB.GetSessionFull(t.Context(), "codex:"+unchangedUUID)
	require.NoError(t, err, "GetSessionFull unchanged before rename")
	require.NotNil(t, unchangedBefore, "expected unchanged Codex session to sync")
	require.NotNil(t, unchangedBefore.SessionName, "expected unchanged session_name")
	assert.Equal(t, "Unchanged title", *unchangedBefore.SessionName)
	require.NotNil(t, unchangedBefore.FileMtime, "expected unchanged file_mtime")

	cutoff := time.Now().Add(-1 * time.Hour)
	newIndexTime := time.Now().Add(-30 * time.Minute)
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Renamed title","updated_at":"2026-06-11T18:00:00Z"}`+"\n"+
			`{"id":"%s","thread_name":"Unchanged title","updated_at":"2026-06-11T17:35:20Z"}`+"\n",
		renamedUUID, unchangedUUID,
	), 0o644))
	require.NoError(t, os.Chtimes(indexPath, newIndexTime, newIndexTime), "chtimes index")

	stats := env.Engine.SyncAllSince(t.Context(), cutoff, nil)
	require.Equal(t, 1, stats.Synced, "SyncAllSince synced = %d, want 1", stats.Synced)

	renamed, err := env.DB.GetSessionFull(t.Context(), "codex:"+renamedUUID)
	require.NoError(t, err, "GetSessionFull renamed after index update")
	require.NotNil(t, renamed, "expected renamed Codex session to remain")
	if assert.NotNil(t, renamed.SessionName, "expected renamed session_name") {
		assert.Equal(t, "Renamed title", *renamed.SessionName)
	}

	unchangedAfter, err := env.DB.GetSessionFull(t.Context(), "codex:"+unchangedUUID)
	require.NoError(t, err, "GetSessionFull unchanged after index update")
	require.NotNil(t, unchangedAfter, "expected unchanged Codex session to remain")
	if assert.NotNil(t, unchangedAfter.SessionName, "expected unchanged session_name") {
		assert.Equal(t, "Unchanged title", *unchangedAfter.SessionName)
	}
	assert.Equal(t, *unchangedBefore.FileMtime, *unchangedAfter.FileMtime,
		"unchanged session should not be reparsed just because the global index mtime advanced")

	unchangedIndexTime := time.Now().Add(-15 * time.Minute)
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Renamed title","updated_at":"2026-06-11T18:00:00Z"}`+"\n"+
			`{"id":"%s","thread_name":"Unchanged title","updated_at":"2026-06-11T17:35:20Z"}`+"\n",
		renamedUUID, unchangedUUID,
	), 0o644))
	require.NoError(t, os.Chtimes(indexPath, unchangedIndexTime, unchangedIndexTime), "chtimes unchanged index")

	stats = env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 0, stats.Synced,
		"SyncAll synced = %d, want 0 when only the global index mtime changed", stats.Synced)
}

func TestSyncPathsCodexIndexEventRefreshesRenamedSession(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	renamedUUID := "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	unchangedUUID := "019eb791-cf7d-75c1-8439-9ed74c1229e2"
	renamedPath := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+renamedUUID+".jsonl",
		testjsonl.NewSessionBuilder().
			AddCodexMeta(syncenv.TsEarly, renamedUUID, "/home/user/code/api", "user").
			AddCodexMessage(syncenv.TsEarlyS1, "user", "Rename me").
			String(),
	)
	unchangedPath := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-45-06-"+unchangedUUID+".jsonl",
		testjsonl.NewSessionBuilder().
			AddCodexMeta(syncenv.TsEarly, unchangedUUID, "/home/user/code/api", "user").
			AddCodexMessage(syncenv.TsEarlyS1, "user", "Leave me").
			String(),
	)

	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Original title","updated_at":"2026-06-11T17:34:20Z"}`+"\n"+
			`{"id":"%s","thread_name":"Unchanged title","updated_at":"2026-06-11T17:35:20Z"}`+"\n",
		renamedUUID, unchangedUUID,
	), 0o644))
	initialTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(renamedPath, initialTime, initialTime), "chtimes renamed")
	require.NoError(t, os.Chtimes(unchangedPath, initialTime, initialTime), "chtimes unchanged")
	require.NoError(t, os.Chtimes(indexPath, initialTime, initialTime), "chtimes index")

	env.Engine.SyncAll(t.Context(), nil)
	unchangedBefore, err := env.DB.GetSessionFull(t.Context(), "codex:"+unchangedUUID)
	require.NoError(t, err, "GetSessionFull unchanged before rename")
	require.NotNil(t, unchangedBefore, "expected unchanged Codex session to sync")
	require.NotNil(t, unchangedBefore.FileMtime, "expected unchanged file_mtime")

	newIndexTime := time.Now().Add(-30 * time.Minute)
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Renamed title","updated_at":"2026-06-11T18:00:00Z"}`+"\n"+
			`{"id":"%s","thread_name":"Unchanged title","updated_at":"2026-06-11T17:35:20Z"}`+"\n",
		renamedUUID, unchangedUUID,
	), 0o644))
	require.NoError(t, os.Chtimes(indexPath, newIndexTime, newIndexTime), "chtimes index")

	// The live watcher only delivers the index path; SyncPaths must translate
	// it into a refresh of the renamed session.
	env.Engine.SyncPaths([]string{indexPath})

	renamed, err := env.DB.GetSessionFull(t.Context(), "codex:"+renamedUUID)
	require.NoError(t, err, "GetSessionFull renamed after index event")
	require.NotNil(t, renamed, "expected renamed Codex session to remain")
	if assert.NotNil(t, renamed.SessionName, "expected renamed session_name") {
		assert.Equal(t, "Renamed title", *renamed.SessionName)
	}

	unchangedAfter, err := env.DB.GetSessionFull(t.Context(), "codex:"+unchangedUUID)
	require.NoError(t, err, "GetSessionFull unchanged after index event")
	require.NotNil(t, unchangedAfter, "expected unchanged Codex session to remain")
	require.NotNil(t, unchangedAfter.FileMtime, "expected unchanged file_mtime after event")
	assert.Equal(t, *unchangedBefore.FileMtime, *unchangedAfter.FileMtime,
		"unchanged session must not be reparsed from an index-only event")
}

func TestSyncAllSinceCodexIndexRefreshDoesNotShadowChangedArchivedDuplicate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	archivedDir := filepath.Join(root, "archived_sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	require.NoError(t, os.MkdirAll(archivedDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir, archivedDir}))

	uuid := "f7a8b9ca-7890-1234-ef01-456789012345"
	liveContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, uuid,
			"/home/user/code/api", "user",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Live copy").
		String()
	archivedContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(
			syncenv.TsEarly, uuid,
			"/home/user/code/api", "user",
		).
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Archived copy").
		AddCodexMessage(syncenv.TsEarlyS5, "assistant", "Updated archive").
		String()

	livePath := env.WriteCodexSession(
		t,
		filepath.Join("2026", "05", "04"),
		"rollout-2026-05-04T02-10-04-"+uuid+".jsonl",
		liveContent,
	)
	archivedPath := env.WriteSession(
		t,
		archivedDir,
		"rollout-2026-05-04T14-31-58-"+uuid+".jsonl",
		liveContent,
	)

	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Original title","updated_at":"2026-05-04T15:00:00Z"}`+"\n",
		uuid,
	), 0o644))
	initialTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(livePath, initialTime, initialTime), "chtimes initial live")
	require.NoError(t, os.Chtimes(archivedPath, initialTime, initialTime), "chtimes initial archived")
	require.NoError(t, os.Chtimes(indexPath, initialTime, initialTime), "chtimes initial index")

	env.Engine.SyncAll(t.Context(), nil)
	assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid))

	newTime := time.Now().Add(-30 * time.Minute)
	cutoff := time.Now().Add(-1 * time.Hour)
	require.NoError(t, os.WriteFile(archivedPath, []byte(archivedContent), 0o644))
	require.NoError(t, os.Chtimes(archivedPath, newTime, newTime), "chtimes archived")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Renamed title","updated_at":"2026-05-04T16:00:00Z"}`+"\n",
		uuid,
	), 0o644))
	require.NoError(t, os.Chtimes(indexPath, newTime, newTime), "chtimes index")

	stats := env.Engine.SyncAllSince(t.Context(), cutoff, nil)
	require.Equal(t, 1, stats.Synced, "SyncAllSince synced = %d, want 1", stats.Synced)

	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "expected Codex session to sync")
	assert.Equal(t, archivedPath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid))
	if assert.NotNil(t, sess.SessionName, "expected renamed session_name") {
		assert.Equal(t, "Renamed title", *sess.SessionName)
	}
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 2)
}

func TestReconcileWatchRootsCodexPreservesLiveDuplicateOfRemovedArchivedCopy(
	t *testing.T,
) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	archivedDir := filepath.Join(root, "archived_sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	require.NoError(t, os.MkdirAll(archivedDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir, archivedDir}))

	uuid := "f7a8b9ca-7890-1234-ef01-456789012345"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Duplicated copy").
		String()

	// Only the archived copy exists at first sync, so the DB tracks it.
	archivedPath := env.WriteSession(
		t, archivedDir, "rollout-2026-05-04T14-31-58-"+uuid+".jsonl", content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.Equal(t, archivedPath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid))

	// The tracked archived copy vanishes while a live dated duplicate remains.
	livePath := env.WriteCodexSession(
		t, filepath.Join("2026", "05", "04"),
		"rollout-2026-05-04T02-10-04-"+uuid+".jsonl", content,
	)
	require.NoError(t, os.Remove(archivedPath))
	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{archivedDir}, false,
	))

	active, err := env.DB.GetSession(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, active,
		"a surviving same-UUID duplicate is a replacement, not a deletion")

	// With every copy gone, reconciliation must still tombstone.
	require.NoError(t, os.Remove(livePath))
	require.NoError(t, env.Engine.ReconcileWatchRoots(
		t.Context(), []string{codexDir, archivedDir}, false,
	))
	tombstoned, err := env.DB.GetSession(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	assert.NotNil(t, tombstoned,
		"deleting the last on-disk copy must still tombstone the session")
}

func TestReconcileWatchRootsCodexReplacementIndexBuildsOncePerPass(
	t *testing.T,
) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		extraLive int
	}{
		{"small archive", 2},
		{"large archive", 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			codexDir := filepath.Join(root, "sessions")
			archivedDir := filepath.Join(root, "archived_sessions")
			require.NoError(t, os.MkdirAll(codexDir, 0o755))
			require.NoError(t, os.MkdirAll(archivedDir, 0o755))
			env := syncenv.Setup(t, WithCodexDirs([]string{codexDir, archivedDir}))

			uuidFor := func(i int) string {
				return fmt.Sprintf("f7a8b9ca-7890-1234-ef01-4567890123%02d", i)
			}
			contentFor := func(uuid string) string {
				return testjsonl.NewSessionBuilder().
					AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
					AddCodexMessage(syncenv.TsEarlyS1, "user", "Copy "+uuid).
					String()
			}
			// Unrelated live sessions scale the archive; per-pass
			// replacement work must not scale with them.
			for i := 10; i < 10+tc.extraLive; i++ {
				env.WriteCodexSession(
					t, filepath.Join("2026", "05", "04"),
					"rollout-2026-05-04T01-00-00-"+uuidFor(i)+".jsonl",
					contentFor(uuidFor(i)),
				)
			}
			archived := make([]string, 3)
			for i := range archived {
				archived[i] = env.WriteSession(
					t, archivedDir,
					"rollout-2026-05-04T14-31-58-"+uuidFor(i)+".jsonl",
					contentFor(uuidFor(i)),
				)
			}
			require.Equal(t,
				3+tc.extraLive, env.Engine.SyncAll(t.Context(), nil).Synced,
			)

			// Every archived copy vanishes; only the first has a
			// surviving live duplicate.
			env.WriteCodexSession(
				t, filepath.Join("2026", "05", "04"),
				"rollout-2026-05-04T02-10-04-"+uuidFor(0)+".jsonl",
				contentFor(uuidFor(0)),
			)
			for _, path := range archived {
				require.NoError(t, os.Remove(path))
			}
			require.NoError(t, env.Engine.ReconcileWatchRoots(
				t.Context(), []string{codexDir, archivedDir}, false,
			))

			preserved, err := env.DB.GetSession(t.Context(), "codex:"+uuidFor(0))
			require.NoError(t, err)
			assert.NotNil(t, preserved,
				"the duplicate-backed session must survive")
			for i := 1; i < 3; i++ {
				gone, err := env.DB.GetSession(t.Context(), "codex:"+uuidFor(i))
				require.NoError(t, err)
				assert.NotNil(t, gone,
					"sessions with no surviving copy must tombstone")
			}
			result := env.Engine.LastReconciliationResult()
			assert.Equal(t, 0, result.Metrics.CodexReplacementIndexBuilds,
				"a streamed pass must answer replacement lookups from the discovery spool without an extra archive walk")
		})
	}
}

func TestSyncPathsCodexIndexEventRefreshesStoredDuplicate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	archivedDir := filepath.Join(root, "archived_sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	require.NoError(t, os.MkdirAll(archivedDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir, archivedDir}))

	uuid := "f7a8b9ca-7890-1234-ef01-456789012345"
	archivedContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Archived copy").
		AddCodexMessage(syncenv.TsEarlyS5, "assistant", "Archived reply").
		String()
	staleLiveContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Stale live copy").
		String()

	// Only the archived copy exists at first sync, so the DB tracks it.
	archivedPath := env.WriteSession(
		t, archivedDir,
		"rollout-2026-05-04T14-31-58-"+uuid+".jsonl",
		archivedContent,
	)
	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Original title","updated_at":"2026-05-04T15:00:00Z"}`+"\n",
		uuid,
	), 0o644))
	initialTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(archivedPath, initialTime, initialTime), "chtimes archived")
	require.NoError(t, os.Chtimes(indexPath, initialTime, initialTime), "chtimes index")

	env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, archivedPath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid),
		"DB must track the archived copy before the rename")

	// A stale live duplicate now exists, and the index records a rename.
	livePath := env.WriteCodexSession(
		t,
		filepath.Join("2026", "05", "04"),
		"rollout-2026-05-04T02-10-04-"+uuid+".jsonl",
		staleLiveContent,
	)
	require.NoError(t, os.Chtimes(livePath, initialTime, initialTime), "chtimes live")
	newIndexTime := time.Now().Add(-30 * time.Minute)
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Renamed title","updated_at":"2026-05-04T16:00:00Z"}`+"\n",
		uuid,
	), 0o644))
	require.NoError(t, os.Chtimes(indexPath, newIndexTime, newIndexTime), "chtimes index rename")

	env.Engine.SyncPaths([]string{indexPath})

	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after index event")
	require.NotNil(t, sess, "expected Codex session to remain")
	assert.Equal(t, archivedPath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid),
		"index rename must refresh the stored archived copy, not the stale live duplicate")
	if assert.NotNil(t, sess.SessionName, "expected renamed session_name") {
		assert.Equal(t, "Renamed title", *sess.SessionName)
	}
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 2)
}

func TestSyncPathsCodexArchivedDuplicateEventPinsChangedFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	archivedDir := filepath.Join(root, "archived_sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	require.NoError(t, os.MkdirAll(archivedDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir, archivedDir}))

	uuid := "f7a8b9ca-7890-1234-ef01-456789012346"
	staleLiveContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Stale live copy").
		String()
	archivedContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Archived copy").
		String()
	updatedArchivedContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Archived copy").
		AddCodexMessage(syncenv.TsEarlyS5, "assistant", "Updated archived reply").
		String()

	livePath := env.WriteCodexSession(
		t,
		filepath.Join("2026", "05", "04"),
		"rollout-2026-05-04T02-10-04-"+uuid+".jsonl",
		staleLiveContent,
	)
	archivedPath := env.WriteSession(
		t, archivedDir,
		"rollout-2026-05-04T14-31-58-"+uuid+".jsonl",
		archivedContent,
	)
	initialTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(livePath, initialTime, initialTime), "chtimes live")
	require.NoError(t, os.Chtimes(archivedPath, initialTime, initialTime), "chtimes archived")

	env.Engine.SyncAll(t.Context(), nil)
	assert.Equal(t, livePath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid))

	newTime := time.Now().Add(-30 * time.Minute)
	require.NoError(t, os.WriteFile(archivedPath, []byte(updatedArchivedContent), 0o644))
	require.NoError(t, os.Chtimes(archivedPath, newTime, newTime), "chtimes archived update")

	env.Engine.SyncPaths([]string{archivedPath})

	assert.Equal(t, archivedPath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid),
		"archived transcript event must parse the changed file, not the stale live duplicate")
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 2)
}

func TestSyncSingleSessionCodexPreservesStoredArchivedDuplicate(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	archivedDir := filepath.Join(root, "archived_sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	require.NoError(t, os.MkdirAll(archivedDir, 0o755))
	env := syncenv.SetupAgentDirs(
		t, parser.AgentCodex, []string{codexDir, archivedDir},
	)

	uuid := "f7a8b9ca-7890-1234-ef01-456789012347"
	archivedContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Archived copy").
		AddCodexMessage(syncenv.TsEarlyS5, "assistant", "Archived reply").
		String()
	staleLiveContent := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Stale live copy").
		String()

	archivedPath := env.WriteSession(
		t, archivedDir,
		"rollout-2026-05-04T14-31-58-"+uuid+".jsonl",
		archivedContent,
	)
	initialTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(archivedPath, initialTime, initialTime), "chtimes archived")

	env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, archivedPath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid),
		"DB must track the archived copy before a stale live duplicate appears")

	livePath := env.WriteCodexSession(
		t,
		filepath.Join("2026", "05", "04"),
		"rollout-2026-05-04T02-10-04-"+uuid+".jsonl",
		staleLiveContent,
	)
	require.NoError(t, os.Chtimes(livePath, initialTime, initialTime), "chtimes live")

	require.NoError(t, env.Engine.SyncSingleSession("codex:"+uuid))

	assert.Equal(t, archivedPath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid),
		"single-session resync must preserve the stored archived source")
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 2)

	require.NoError(t, env.Engine.RefreshSessionByIDContext(t.Context(), "codex:"+uuid))
	assert.Equal(t, archivedPath, env.DB.GetSessionFilePath(t.Context(), "codex:"+uuid),
		"ID refresh must preserve the archived source when no labeled copy exists")
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 2)
}

func TestSyncPathsGeminiRejectsWrongStructure(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	sessionID := "gem-wrong-struct"
	content := testjsonl.GeminiSessionJSON(
		sessionID, "somehash", syncenv.TsEarly, syncenv.TsEarlyS5,
		[]map[string]any{
			testjsonl.GeminiUserMsg(
				"m1", syncenv.TsEarly, "Hello",
			),
		},
	)

	// Write session-*.json directly under GeminiDir (wrong)
	path1 := env.WriteGeminiSession(
		t, "session-wrong.json", content,
	)
	// Write under tmp/<hash> but without /chats/ dir
	path2 := env.WriteGeminiSession(
		t,
		filepath.Join("tmp", "abc123", "session-bad.json"),
		content,
	)

	env.Engine.SyncPaths([]string{path1, path2})

	sess, _ := env.DB.GetSession(
		t.Context(), "gemini:"+sessionID,
	)
	assert.Nil(t, sess, "Gemini file outside tmp/<hash>/chats "+"should be ignored")
}

func TestSyncPathsAmp(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := `{"id":"T-019ca26f-aaaa-bbbb-cccc-dddddddddddd","created":1704103200000,"title":"Amp session","env":{"initial":{"trees":[{"displayName":"amp_proj"}]}},"messages":[{"role":"user","content":[{"type":"text","text":"hello from amp"}]},{"role":"assistant","content":[{"type":"text","text":"hi"}]}]}`

	path := env.WriteAmpThread(
		t, "T-019ca26f-aaaa-bbbb-cccc-dddddddddddd.json",
		content,
	)

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionState(
		t, env.DB,
		"amp:T-019ca26f-aaaa-bbbb-cccc-dddddddddddd",
		func(sess *db.Session) {
			assert.Equal(t, "amp", sess.Agent, "agent = %q, want amp", sess.Agent)
		},
	)
	syncenv.AssertSessionMessageCount(
		t, env.DB,
		"amp:T-019ca26f-aaaa-bbbb-cccc-dddddddddddd", 2,
	)

	updated := `{"id":"T-019ca26f-aaaa-bbbb-cccc-dddddddddddd","created":1704103200000,"title":"Amp session","env":{"initial":{"trees":[{"displayName":"amp_proj"}]}},"messages":[{"role":"user","content":[{"type":"text","text":"hello from amp"}]},{"role":"assistant","content":[{"type":"text","text":"hi"}]},{"role":"assistant","content":[{"type":"text","text":"incremental update"}]}]}`
	os.WriteFile(path, []byte(updated), 0o644)

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionMessageCount(
		t, env.DB,
		"amp:T-019ca26f-aaaa-bbbb-cccc-dddddddddddd", 3,
	)
}

func TestSyncPathsAmpRejectsWrongStructure(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := `{"id":"T-019ca26f-aaaa-bbbb-cccc-dddddddddddd","created":1704103200000,"title":"Amp session","messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`

	// Nested paths under ampDir should be ignored.
	nested := env.WriteAmpThread(
		t, filepath.Join("nested", "T-019ca26f-aaaa-bbbb-cccc-dddddddddddd.json"),
		content,
	)
	// Non-thread filename pattern at ampDir root should be ignored.
	wrongName := env.WriteAmpThread(
		t, "thread-019ca26f-aaaa-bbbb-cccc-dddddddddddd.json",
		content,
	)
	// Malformed thread ID should be ignored.
	malformed := env.WriteAmpThread(
		t, "T-.json",
		content,
	)

	env.Engine.SyncPaths([]string{nested, wrongName, malformed})

	sess, _ := env.DB.GetSession(
		t.Context(), "amp:T-019ca26f-aaaa-bbbb-cccc-dddddddddddd",
	)
	assert.Nil(t, sess, "Amp files outside root-level valid T-<id>.json should be ignored")
}

func TestSyncPathsStatsUpdated(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Hello").
		String()

	path := env.WriteClaudeSession(
		t, "proj", "stats-test.jsonl", content,
	)

	env.Engine.SyncPaths([]string{path})

	stats := env.Engine.LastSyncStats()
	assert.Equal(t, 1, stats.Synced, "LastSyncStats.Synced = %d, want 1", stats.Synced)
	lastSync := env.Engine.LastSync()
	assert.False(t, lastSync.IsZero(), "LastSync should be set after SyncPaths")
}

func TestSyncPathsClaudeParentSessionID(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			syncenv.TsZero, "Hello", "parent-uuid",
		).
		AddClaudeAssistant(tsZeroS5, "Hi there!").
		String()

	path := env.WriteClaudeSession(
		t, "test-proj", "child-test.jsonl", content,
	)

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionState(
		t, env.DB, "child-test",
		func(sess *db.Session) {
			require.NotNil(t, sess.ParentSessionID,
				"parent_session_id = %v, want %q", sess.ParentSessionID, "parent-uuid")
			assert.Equal(t, "parent-uuid", *sess.ParentSessionID,
				"parent_session_id = %v, want %q", sess.ParentSessionID, "parent-uuid")
		},
	)
}

func TestSyncPathsClaudeNoParentSessionID(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Hello").
		String()

	path := env.WriteClaudeSession(
		t, "test-proj", "no-parent-test.jsonl", content,
	)

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionState(
		t, env.DB, "no-parent-test",
		func(sess *db.Session) {
			assert.Nil(t, sess.ParentSessionID, "parent_session_id = %v, want nil", sess.ParentSessionID)
		},
	)
}

func TestSyncSubagentSetsParentSessionID(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Create parent session
	parentContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Build the feature").
		AddClaudeAssistant(syncenv.TsEarlyS5, "On it.").
		String()

	env.WriteClaudeSession(
		t, "test-proj", "parent-uuid.jsonl", parentContent,
	)

	// Create subagent file with sessionId pointing to parent
	subContent := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			syncenv.TsEarly, "Do subtask", "parent-uuid",
		).
		AddClaudeAssistant(syncenv.TsEarlyS5, "Subtask done.").
		String()

	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"test-proj", "parent-uuid",
			"subagents", "agent-worker1.jsonl",
		),
		subContent,
	)

	// SyncAll should discover both parent and subagent
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2, Synced: 2, Skipped: 0})

	// Verify parent has no parent_session_id
	syncenv.AssertSessionState(
		t, env.DB, "parent-uuid",
		func(sess *db.Session) {
			assert.Nil(t, sess.ParentSessionID, "parent parent_session_id = %v, want nil", sess.ParentSessionID)
		},
	)

	// Verify subagent has parent_session_id set
	syncenv.AssertSessionState(
		t, env.DB, "agent-worker1",
		func(sess *db.Session) {
			require.NotNil(t, sess.ParentSessionID,
				"subagent parent_session_id = %v, want %q", sess.ParentSessionID, "parent-uuid")
			assert.Equal(t, "parent-uuid", *sess.ParentSessionID,
				"subagent parent_session_id = %v, want %q", sess.ParentSessionID, "parent-uuid")
			assert.Equal(t, "claude", sess.Agent, "agent = %q, want claude", sess.Agent)
		},
	)
	syncenv.AssertSessionMessageCount(t, env.DB, "agent-worker1", 2)

	// Verify FindSourceFile works for subagent
	src := env.Engine.FindSourceFile(t.Context(), "agent-worker1")
	assert.NotEmpty(t, src, "FindSourceFile returned empty for subagent")
}

func TestSyncClaudeToolResultAgentIDLinksSubagentToolCall(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	parentContent := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"Build the feature"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"u2","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_agent_result","name":"Agent","input":{"description":"inspect schema","subagent_type":"Explore","prompt":"inspect the schema"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:05Z","uuid":"u3","parentUuid":"u2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_agent_result","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"abc123def4567890"}}`,
	}, "\n")

	env.WriteClaudeSession(
		t, "test-proj", "parent-agentid.jsonl", parentContent,
	)

	subContent := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			syncenv.TsEarly, "Do subtask", "parent-agentid",
		).
		AddClaudeAssistant(syncenv.TsEarlyS5, "Subtask done.").
		String()

	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"test-proj", "parent-agentid",
			"subagents", "agent-abc123def4567890.jsonl",
		),
		subContent,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2, Synced: 2, Skipped: 0})

	var got string
	err := env.DB.Reader().QueryRow(t.Context(), `
		SELECT subagent_session_id
		FROM tool_calls
		WHERE session_id = ? AND tool_use_id = ?`,
		"parent-agentid", "toolu_agent_result",
	).Scan(&got)
	require.NoError(t, err, "query linked subagent tool call")
	assert.Equal(t, "agent-abc123def4567890", got, "subagent_session_id = %q, want %q", got, "agent-abc123def4567890")
}

func TestSyncClaudeSameMessageIDAgentChunksLinkAllSubagents(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	parentContent := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"summarize with subagents"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"id":"msg_same","content":[{"type":"text","text":"Launching agents."}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:02Z","uuid":"a2","parentUuid":"a1","message":{"id":"msg_same","content":[{"type":"tool_use","id":"toolu_first","name":"Agent","input":{"description":"first","subagent_type":"Explore","prompt":"first"}}],"usage":{"input_tokens":1,"output_tokens":2},"stop_reason":"tool_use"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:03Z","uuid":"a3","parentUuid":"a2","message":{"id":"msg_same","content":[{"type":"tool_use","id":"toolu_second","name":"Agent","input":{"description":"second","subagent_type":"Explore","prompt":"second"}}],"usage":{"input_tokens":1,"output_tokens":3},"stop_reason":"tool_use"}}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:04Z","uuid":"a4","parentUuid":"a3","message":{"id":"msg_same","content":[{"type":"tool_use","id":"toolu_third","name":"Agent","input":{"description":"third","subagent_type":"Explore","prompt":"third"}}],"usage":{"input_tokens":1,"output_tokens":4},"stop_reason":"tool_use"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:05Z","uuid":"r1","parentUuid":"a2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_first","content":"done first"}]},"toolUseResult":{"status":"completed","agentId":"childfirst"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:06Z","uuid":"r2","parentUuid":"a3","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_second","content":"done second"}]},"toolUseResult":{"status":"completed","agentId":"childsecond"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:07Z","uuid":"r3","parentUuid":"a4","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_third","content":"done third"}]},"toolUseResult":{"status":"completed","agentId":"childthird"}}`,
	}, "\n")

	env.WriteClaudeSession(
		t, "test-proj", "parent-same-message.jsonl", parentContent,
	)

	for _, child := range []string{"childfirst", "childsecond", "childthird"} {
		subContent := testjsonl.NewSessionBuilder().
			AddClaudeUserWithSessionID(
				syncenv.TsEarly, "Do "+child, "parent-same-message",
			).
			AddClaudeAssistant(syncenv.TsEarlyS5, child+" done.").
			String()
		env.WriteSession(
			t, env.ClaudeDir,
			filepath.Join(
				"test-proj", "parent-same-message",
				"subagents", "agent-"+child+".jsonl",
			),
			subContent,
		)
	}

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 4, Synced: 4, Skipped: 0})

	rows, err := env.DB.Reader().Query(t.Context(), `
		SELECT tool_use_id, subagent_session_id
		FROM tool_calls
		WHERE session_id = ?
		ORDER BY tool_use_id`,
		"parent-same-message",
	)
	require.NoError(t, err, "query linked subagent tool calls")
	defer rows.Close()

	got := map[string]string{}
	for rows.Next() {
		var toolUseID, subagentSessionID string
		require.NoError(t, rows.Scan(&toolUseID, &subagentSessionID), "scan linked subagent tool call")
		got[toolUseID] = subagentSessionID
	}
	require.NoError(t, rows.Err(), "iterate linked subagent tool calls")

	want := map[string]string{
		"toolu_first":  "agent-childfirst",
		"toolu_second": "agent-childsecond",
		"toolu_third":  "agent-childthird",
	}
	require.Len(t, got, len(want), "linked tool calls = %v, want %v", got, want)
	for toolUseID, wantSessionID := range want {
		assert.Equal(t, wantSessionID, got[toolUseID], "%s subagent_session_id = %q, want %q", toolUseID, got[toolUseID], wantSessionID)
	}
}

func checkRefreshQueues(t *testing.T, engine *sync.Engine, id string, wantQueued bool) error {
	t.Helper()
	done := make(chan struct{})
	var refreshErr error
	require.NoError(t, engine.RunExclusive(func() error {
		go func() {
			refreshErr = engine.RefreshSessionWithSubagentsContext(t.Context(), id)
			close(done)
		}()
		require.Eventually(t, func() bool {
			select {
			case <-done:
				return true
			default:
				return engine.LiveSyncWaiting()
			}
		}, 10*time.Second, 10*time.Millisecond)
		assert.Equal(t, wantQueued, engine.LiveSyncWaiting(), "refresh of %s", id)
		return nil
	}))
	<-done
	return refreshErr
}

func TestRefreshQueuesForChangedClaudeSubagents(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	t.Cleanup(env.Engine.Close)
	parent := env.WriteClaudeSession(t, "proj", "parent.jsonl", testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("hello", syncenv.TsZero)))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	child := env.WriteSession(t, env.ClaudeDir, filepath.Join("proj", "parent", "subagents", "agent-child.jsonl"),
		testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID(syncenv.TsZero, "task", "parent").String())
	require.NoError(t, checkRefreshQueues(t, env.Engine, "parent", true))
	require.NoError(t, checkRefreshQueues(t, env.Engine, "parent", false))
	testutil.AppendFile(t, child, testjsonl.ClaudeAssistantJSON("working", tsZeroS5)+"\n")
	require.NoError(t, checkRefreshQueues(t, env.Engine, "parent", true))
	require.NoError(t, checkRefreshQueues(t, env.Engine, "parent", false))
	testutil.AppendFile(t, parent, testjsonl.ClaudeUserJSON("follow up", syncenv.TsEarly)+"\n")
	require.NoError(t, checkRefreshQueues(t, env.Engine, "parent", true))
	syncenv.AssertSessionMessageCount(t, env.DB, "parent", 2)
	require.NoError(t, checkRefreshQueues(t, env.Engine, "parent", false))
	require.NoError(t, os.Remove(parent))
	require.NoError(t, checkRefreshQueues(t, env.Engine, "parent", false))
	testutil.AppendFile(t, child, testjsonl.ClaudeAssistantJSON("done", syncenv.TsEarly)+"\n")
	require.ErrorIs(t, checkRefreshQueues(t, env.Engine, "parent", true), sync.ErrSourceFileNotFound)
	require.NoError(t, checkRefreshQueues(t, env.Engine, "parent", false))
}

type codexLookupFactory struct {
	parser.ProviderFactory
	searches atomic.Int64
}

func (f *codexLookupFactory) NewProvider(cfg parser.ProviderConfig) parser.Provider {
	p := f.ProviderFactory.NewProvider(cfg)
	return codexLookupProvider{p, p.(parser.MultiFileStatHasher), f}
}

type codexLookupProvider struct {
	parser.Provider
	parser.MultiFileStatHasher
	factory *codexLookupFactory
}

func (p codexLookupProvider) FindSource(ctx context.Context, req parser.FindSourceRequest) (parser.SourceRef, bool, error) {
	// Without a stored path Codex searches all roots for labeled copies.
	if req.StoredFilePath == "" {
		p.factory.searches.Add(1)
	}
	return p.Provider.FindSource(ctx, req)
}

func TestRefreshAppendedCodexSearchesRootsOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	archive := dbtest.OpenTestDB(t)
	path := syncfixture.WriteCodexRollout(t, root, "01", "rollout-2026-09-01T10-00-00-"+checkpointTestUUID+".jsonl", checkpointCodexInitial())
	delegate, ok := providers.FactoryByType(parser.AgentCodex)
	require.True(t, ok)
	factory := &codexLookupFactory{ProviderFactory: delegate}
	engine := sync.NewEngine(ctx, archive, sync.EngineConfig{
		AgentDirs:         map[parser.AgentType][]string{parser.AgentCodex: {root}},
		ProviderFactories: []parser.ProviderFactory{factory}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.NoError(t, engine.SyncPathsContext(ctx, []string{path}))
	factory.searches.Store(0)
	testutil.AppendFile(t, path, testjsonl.CodexMsgJSON("user", "new message", "2024-01-01T10:00:03Z")+"\n")
	require.NoError(t, engine.RefreshSessionWithSubagentsContext(ctx, "codex:"+checkpointTestUUID))
	assert.Equal(t, int64(1), factory.searches.Load())
	syncenv.AssertSessionMessageCount(t, archive, "codex:"+checkpointTestUUID, 3)
}

func TestRefreshQueuesForUncommittedCodexRewrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := syncenv.SetupAgent(t, parser.AgentCodex)
	t.Cleanup(env.Engine.Close)
	const id = "c1d2e3f4-1234-4abc-9def-0123456789ae"
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(id, "/workspace/project", "user", syncenv.TsEarly),
		testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(t, filepath.Join("2026", "07", "14"), "rollout-2026-07-14T12-00-00-"+id+".jsonl", content)
	require.Equal(t, 1, env.Engine.SyncAll(ctx, nil).Synced)
	require.NoError(t, checkRefreshQueues(t, env.Engine, "codex:"+id, false))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(content, "hello", "other", 1)), 0o644))
	require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
	require.NoError(t, checkRefreshQueues(t, env.Engine, "codex:"+id, true))
	require.NoError(t, env.DB.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TRIGGER fail_rewrite BEFORE INSERT ON messages
			BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
		return err
	}))
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(content, "hello", "replacement", 1)), 0o644))
	require.Equal(t, 1, env.Engine.SyncAll(ctx, nil).Failed)
	require.NoError(t, env.DB.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DROP TRIGGER fail_rewrite")
		return err
	}))
	require.NoError(t, checkRefreshQueues(t, env.Engine, "codex:"+id, true))
	require.NoError(t, os.Remove(path))
	require.NoError(t, checkRefreshQueues(t, env.Engine, "codex:"+id, false))
}

func TestRefreshQueuesForOtherAgents(t *testing.T) {
	t.Parallel()
	root, _ := createCodebuffSingleSession(t)
	archive := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), archive, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodebuff: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, checkRefreshQueues(t, engine, "codebuff:project-0:2026-07-15T10-00-00.000Z", true))

	env := syncenv.SetupAgent(t, parser.AgentGemini)
	t.Cleanup(env.Engine.Close)
	path := env.WriteGeminiSession(t, filepath.Join("tmp", "proj", "chats", "session-001.json"),
		testjsonl.GeminiSessionJSON("gone", "proj", syncenv.TsEarly, syncenv.TsEarlyS5, []map[string]any{
			testjsonl.GeminiUserMsg("m1", syncenv.TsEarly, "hello"),
		}))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.Remove(path))
	require.ErrorIs(t, checkRefreshQueues(t, env.Engine, "gemini:gone", true), sync.ErrSourceFileNotFound)
}

func TestSyncPathsClaudeSubagent(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Create parent session
	parentContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Hello").
		AddClaudeAssistant(tsZeroS5, "Hi!").
		String()

	env.WriteClaudeSession(
		t, "test-proj", "parent-sess.jsonl", parentContent,
	)

	// Create subagent file with sessionId pointing to parent
	subagentContent := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			syncenv.TsZero, "Do subtask", "parent-sess",
		).
		AddClaudeAssistant(tsZeroS5, "Done.").
		String()

	subPath := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"test-proj", "parent-sess",
			"subagents", "agent-sub1.jsonl",
		),
		subagentContent,
	)

	// SyncPaths should accept the subagent path
	env.Engine.SyncPaths([]string{subPath})

	syncenv.AssertSessionState(
		t, env.DB, "agent-sub1",
		func(sess *db.Session) {
			assert.Equal(t, "claude", sess.Agent, "agent = %q, want claude", sess.Agent)
		},
	)
}

func TestSyncPathsClaudeSubagentUsesCompanionDirectoryParent(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	parentContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Hello").
		AddClaudeAssistant(tsZeroS5, "Hi!").
		String()

	env.WriteClaudeSession(
		t, "test-proj", "parent-sess.jsonl", parentContent,
	)

	subagentContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Do subtask").
		AddClaudeAssistant(tsZeroS5, "Done.").
		String()

	subPath := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"test-proj", "parent-sess",
			"subagents", "agent-sub1.jsonl",
		),
		subagentContent,
	)

	env.Engine.SyncPaths([]string{subPath})

	syncenv.AssertSessionState(
		t, env.DB, "agent-sub1",
		func(sess *db.Session) {
			require.NotNil(t, sess.ParentSessionID,
				"subagent parent_session_id = %v, want %q", sess.ParentSessionID, "parent-sess")
			assert.Equal(t, "parent-sess", *sess.ParentSessionID,
				"subagent parent_session_id = %v, want %q", sess.ParentSessionID, "parent-sess")
			assert.Equal(t, "subagent", sess.RelationshipType,
				"relationship_type = %q, want subagent", sess.RelationshipType)
		},
	)
}

func TestSyncSessionWithSubagentsRefreshesNestedChildFromSubagent(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	rootContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Coordinate the work").
		AddClaudeAssistant(tsZeroS5, "Delegating.").
		String()
	env.WriteClaudeSession(
		t, "test-proj", "root-session.jsonl", rootContent,
	)

	orchestratorContent := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","sessionId":"root-session","message":{"content":"Investigate"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","sessionId":"root-session","message":{"content":[{"type":"tool_use","id":"toolu_nested","name":"Agent","input":{"description":"nested","subagent_type":"Explore","prompt":"inspect"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"u2","parentUuid":"a1","sessionId":"root-session","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_nested","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"nested-child"}}`,
	)
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"test-proj", "root-session", "subagents",
			"agent-orchestrator.jsonl",
		),
		orchestratorContent,
	)

	syncenv.RunSyncAndAssert(
		t, env.Engine,
		sync.SyncStats{TotalSessions: 2, Synced: 2, Skipped: 0},
	)

	nestedContent := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			syncenv.TsEarly, "Inspect the code", "root-session",
		).
		AddClaudeAssistant(syncenv.TsEarlyS5, "Inspection complete.").
		String()
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"test-proj", "root-session", "subagents",
			"workflows", "wf-1", "agent-nested-child.jsonl",
		),
		nestedContent,
	)

	require.NoError(t, env.Engine.SyncSessionWithSubagentsContext(
		t.Context(), "agent-orchestrator",
	))
	syncenv.AssertSessionState(
		t, env.DB, "agent-nested-child",
		func(sess *db.Session) {
			require.NotNil(t, sess.ParentSessionID)
			assert.Equal(
				t, "agent-orchestrator", *sess.ParentSessionID,
			)
			assert.Equal(t, "subagent", sess.RelationshipType)
		},
	)
}

func TestSyncPathsClaudeNestedWorkflowSubagent(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	subagentContent := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			syncenv.TsZero, "Deep research", "parent-sess",
		).
		AddClaudeAssistant(tsZeroS5, "Done.").
		String()

	subPath := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"test-proj", "parent-sess",
			"subagents", "workflows", "wf-123",
			"agent-deep.jsonl",
		),
		subagentContent,
	)

	env.Engine.SyncPaths([]string{subPath})

	syncenv.AssertSessionState(
		t, env.DB, "agent-deep",
		func(sess *db.Session) {
			assert.Equal(t, "claude", sess.Agent, "agent = %q, want claude", sess.Agent)
		},
	)
}

func TestSyncPathsClaudeRejectsNonAgentInSubagents(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Hello").
		String()

	// Write a non-agent file in subagents dir
	path := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj", "session",
			"subagents", "not-agent.jsonl",
		),
		content,
	)

	env.Engine.SyncPaths([]string{path})

	sess, _ := env.DB.GetSession(
		t.Context(), "not-agent",
	)
	assert.Nil(t, sess, "non-agent file in subagents dir "+"should be rejected")
}

func TestSyncPathsClaudeRejectsNested(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "Hello").
		String()

	// Write at proj/subdir/nested.jsonl — should be rejected
	// since Claude expects exactly <project>/<session>.jsonl.
	path := env.WriteClaudeSession(
		t, filepath.Join("proj", "subdir"),
		"nested.jsonl", content,
	)

	env.Engine.SyncPaths([]string{path})

	sess, _ := env.DB.GetSession(
		t.Context(), "nested",
	)
	assert.Nil(t, sess, "nested Claude path should be rejected "+"(only <project>/<session>.jsonl allowed)")
}

// TestSyncEngineOpenCodeBulkSync verifies that SyncAll
// discovers OpenCode sessions and fully replaces messages
// when content changes in place (same ordinals, different
// text/tool data).
func TestSyncEngineOpenCodeBulkSync(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)

	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "proj-1", "/home/user/code/myapp")

	sessionID := "oc-sess-001"
	var timeCreated int64 = 1704067200000 // 2024-01-01T00:00:00Z
	var timeUpdated int64 = 1704067205000 // +5s

	oc.AddSession(
		t, sessionID, "proj-1",
		timeCreated, timeUpdated,
	)
	oc.AddMessage(
		t, "msg-u1", sessionID, "user", timeCreated,
	)
	oc.AddMessage(
		t, "msg-a1", sessionID, "assistant",
		timeCreated+1,
	)
	oc.AddTextPart(
		t, "part-u1", sessionID, "msg-u1",
		"original question", timeCreated,
	)
	oc.AddTextPart(
		t, "part-a1", sessionID, "msg-a1",
		"original answer", timeCreated+1,
	)

	// First SyncAll should discover and store the session.
	env.Engine.SyncAll(t.Context(), nil)

	agentviewID := "opencode:" + sessionID
	syncenv.AssertSessionState(t, env.DB, agentviewID,
		func(sess *db.Session) {
			assert.Equal(t, "opencode", sess.Agent, "agent = %q, want opencode", sess.Agent)
		},
	)
	syncenv.AssertSessionMessageCount(t, env.DB, agentviewID, 2)
	assertMessageContent(
		t, env.DB, agentviewID,
		"original question", "original answer",
	)

	// Mutate the session in place: replace content but
	// keep the same number of messages (same ordinals).
	// Bump time_updated so the sync engine detects it.
	oc.ReplaceTextContent(
		t, sessionID,
		"updated question", "updated answer",
		timeCreated,
	)
	oc.UpdateSessionTime(t, sessionID, timeUpdated+1000)

	// Second SyncAll should fully replace messages.
	env.Engine.SyncAll(t.Context(), nil)

	assertMessageContent(
		t, env.DB, agentviewID,
		"updated question", "updated answer",
	)

	// Third SyncAll with no changes should be a no-op
	// (time_updated unchanged, so session is skipped).
	env.Engine.SyncAll(t.Context(), nil)

	assertMessageContent(
		t, env.DB, agentviewID,
		"updated question", "updated answer",
	)
}

func TestSyncEngineOpenCodeDataVersionRefreshesUnchangedCwdProject(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.MustExec(t, "add session directory column",
		`ALTER TABLE session
		 ADD COLUMN directory TEXT NOT NULL DEFAULT ''`,
	)
	oc.AddProject(t, "global", "/")

	const sessionID = "oc-global-session"
	oc.MustExec(t, "insert session directory",
		`INSERT INTO session
			(id, project_id, directory, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?)`,
		sessionID, "global", "/home/user/code/lonely-app",
		int64(1704067200000), int64(1704067205000),
	)
	oc.AddMessage(t, "msg-u1", sessionID, "user", 1704067200000)
	oc.AddTextPart(
		t, "part-u1", sessionID, "msg-u1", "hello", 1704067200000,
	)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)

	agentviewID := "opencode:" + sessionID
	stored := openCodeStoredSession(t, env.DB, agentviewID)
	stored.Cwd = "/"
	stored.Project = "unknown"
	require.NoError(t, env.DB.UpsertSession(t.Context(), *stored))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), agentviewID, 70))

	sourceState, ok := parser.StatSQLiteContainerState(oc.Path)
	require.True(t, ok)
	stats = env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)
	afterState, ok := parser.StatSQLiteContainerState(oc.Path)
	require.True(t, ok)
	assert.Equal(t, sourceState, afterState, "source database must remain unchanged")

	syncenv.AssertSessionState(t, env.DB, agentviewID, func(sess *db.Session) {
		assert.Equal(t, "/home/user/code/lonely-app", sess.Cwd)
		assert.Equal(t, "lonely_app", sess.Project)
		assert.Equal(t, db.CurrentDataVersion(), sess.DataVersion)
	})
}

func TestSyncEngineOpenCodeStorageMalformedProjectPreservesArchive(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	const sessionID = "oc-storage-malformed-project"
	oc.AddSession(
		t, "legacy-project", sessionID, "", "Malformed Project",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(t, sessionID, "msg-user", "user", 1704067200000, nil)
	oc.AddTextPart(t, sessionID, "msg-user", "part-user", "question", 1704067200000)
	projectPath := filepath.Join(
		env.OpencodeDir, "storage", "project", "legacy-project.json",
	)
	oc.WriteJSON(t, projectPath, map[string]any{
		"id": "legacy-project", "worktree": "/home/user/code/legacy-app",
	})

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	require.Equal(t, 1, stats.Synced)
	syncenv.AssertSessionState(t, env.DB, "opencode:"+sessionID, func(sess *db.Session) {
		assert.Equal(t, "/home/user/code/legacy-app", sess.Cwd)
		assert.Equal(t, "legacy_app", sess.Project)
	})

	require.NoError(t, os.WriteFile(projectPath, []byte("{"), 0o644))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(projectPath, future, future))
	err := env.Engine.SyncPathsContext(
		t.Context(), []string{projectPath},
	)
	require.Error(t, err, "malformed project metadata must be reported by scoped sync")
	syncenv.AssertSessionState(t, env.DB, "opencode:"+sessionID, func(sess *db.Session) {
		assert.Equal(t, "/home/user/code/legacy-app", sess.Cwd)
		assert.Equal(t, "legacy_app", sess.Project)
	})
}

func TestSyncEngineOpenCodeStorageDataVersionRefreshesArchivedCwdProject(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	const sessionID = "oc-storage-data-version-project"
	oc.AddSession(
		t, "legacy-project", sessionID, "", "Data Version Project",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(t, sessionID, "msg-user", "user", 1704067200000, nil)
	oc.AddTextPart(t, sessionID, "msg-user", "part-user", "question", 1704067200000)
	projectPath := filepath.Join(
		env.OpencodeDir, "storage", "project", "legacy-project.json",
	)
	oc.WriteJSON(t, projectPath, map[string]any{
		"id": "legacy-project", "worktree": "/home/user/code/legacy-app",
	})

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1, Skipped: 0,
	})
	stored := openCodeStoredSession(t, env.DB, "opencode:"+sessionID)
	stored.Cwd = ""
	stored.Project = "unknown"
	require.NoError(t, env.DB.UpsertSession(t.Context(), *stored))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(),
		"opencode:"+sessionID, db.CurrentDataVersion()-1,
	))

	require.NoError(t, env.Engine.SyncPathsContext(
		t.Context(), []string{projectPath},
	))
	syncenv.AssertSessionState(t, env.DB, "opencode:"+sessionID, func(sess *db.Session) {
		assert.Equal(t, "/home/user/code/legacy-app", sess.Cwd)
		assert.Equal(t, "legacy_app", sess.Project)
		assert.Equal(t, db.CurrentDataVersion(), sess.DataVersion)
	})
}

func TestSyncEngineOpenCodeReviewWithGeneratedTitleIsAutomated(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "proj-1", "/home/user/code/myapp")

	sessionID := "oc-review-title"
	timeCreated := int64(1704067200000)
	timeUpdated := int64(1704067205000)
	oc.MustExec(t, "insert titled session",
		`INSERT INTO session
			(id, project_id, title, time_created, time_updated)
		 VALUES (?, ?, ?, ?, ?)`,
		sessionID, "proj-1", "Review generated title",
		timeCreated, timeUpdated,
	)
	oc.AddMessage(t, "msg-u1", sessionID, "user", timeCreated)
	oc.AddMessage(t, "msg-a1", sessionID, "assistant", timeCreated+1)
	oc.AddTextPart(
		t, "part-u1", sessionID, "msg-u1",
		"You are a code reviewer. Review the code changes shown below.",
		timeCreated,
	)
	oc.AddTextPart(
		t, "part-a1", sessionID, "msg-a1",
		"Review complete.", timeCreated+1,
	)

	env.Engine.SyncAll(t.Context(), nil)

	agentviewID := "opencode:" + sessionID
	syncenv.AssertSessionState(t, env.DB, agentviewID,
		func(sess *db.Session) {
			assert.True(t, sess.IsAutomated,
				"OpenCode review sessions with generated titles must still be classified as automated")
		},
	)

	page, err := env.DB.ListSessions(
		t.Context(),
		db.SessionFilter{ExcludeAutomated: true, Limit: 10},
	)
	require.NoError(t, err, "ListSessions exclude automated")
	assert.Empty(t, page.Sessions,
		"automated OpenCode review should be excluded")
}

func TestSyncEngineOpenCodeStorageBulkSync(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionPath := oc.AddSession(
		t, "global", "oc-storage-1",
		"/home/user/code/myapp", "Storage Sync",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, "oc-storage-1", "msg-u1", "user",
		1704067200000, nil,
	)
	oc.AddTextPart(
		t, "oc-storage-1", "msg-u1", "part-u1",
		"hello from storage", 1704067200000,
	)
	oc.AddMessage(
		t, "oc-storage-1", "msg-a1", "assistant",
		1704067201000, map[string]any{
			"modelID": "gpt-5.2-codex",
		},
	)
	oc.AddTextPart(
		t, "oc-storage-1", "msg-a1", "part-a1",
		"reply from storage", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	syncenv.AssertSessionState(t, env.DB, "opencode:oc-storage-1",
		func(sess *db.Session) {
			assert.Equal(t, "opencode", sess.Agent, "agent = %q, want opencode", sess.Agent)
		},
	)
	assert.Equal(t, sessionPath, env.Engine.FindSourceFile(t.Context(), "opencode:oc-storage-1"))
	assertMessageContent(
		t, env.DB, "opencode:oc-storage-1",
		"hello from storage", "reply from storage",
	)
}

func TestSyncSingleSessionOpenCodeSQLiteFallback(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "proj-1", "/home/user/code/myapp")

	sessionID := "oc-sqlite-sync-single"
	timeCreated := int64(1704067200000)
	timeUpdated := int64(1704067205000)

	oc.AddSession(
		t, sessionID, "proj-1",
		timeCreated, timeUpdated,
	)
	oc.AddMessage(
		t, "msg-u1", sessionID, "user", timeCreated,
	)
	oc.AddMessage(
		t, "msg-a1", sessionID, "assistant", timeCreated+1,
	)
	oc.AddTextPart(
		t, "part-u1", sessionID, "msg-u1",
		"original sqlite question", timeCreated,
	)
	oc.AddTextPart(
		t, "part-a1", sessionID, "msg-a1",
		"original sqlite answer", timeCreated+1,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	oc.ReplaceTextContent(
		t, sessionID,
		"updated sqlite question",
		"updated sqlite answer",
		timeCreated,
	)
	oc.UpdateSessionTime(t, sessionID, timeUpdated+1000)

	err := env.Engine.SyncSingleSession(
		"opencode:" + sessionID,
	)
	require.NoError(t, err, "SyncSingleSession")

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"updated sqlite question",
		"updated sqlite answer",
	)
}

func TestSyncSingleSessionOpenCodeSQLiteFallbackPreservesStorageArchive(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-sqlite-single-preserve"
	storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Storage Archive",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-u1", "user",
		1704067200000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"hello storage", 1704067200000,
	)
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"storage archive answer", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	err := os.RemoveAll(
		filepath.Join(env.OpencodeDir, "storage"),
	)
	require.NoError(t, err, "remove storage tree")

	sqlite := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	sqlite.AddProject(t, "proj-1", "/home/user/code/myapp")
	sqlite.AddSession(
		t, sessionID, "proj-1",
		1704067200000, 1704067205000,
	)
	sqlite.AddMessage(
		t, "sqlite-msg-u1", sessionID, "user",
		1704067200000,
	)
	sqlite.AddTextPart(
		t, "sqlite-part-u1", sessionID, "sqlite-msg-u1",
		"hello sqlite fallback", 1704067200000,
	)

	err = env.Engine.SyncSingleSession(
		"opencode:" + sessionID,
	)
	require.NoError(t, err, "SyncSingleSession")

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"hello storage", "storage archive answer",
	)
}

func TestOpenCodeSQLiteRootSyncPathsAndStaleReparse(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	const projectID = "proj-1"
	oc.AddProject(t, projectID, "/home/user/code/myapp")

	const (
		timeCreated = int64(1704067200000)
		timeUpdated = int64(1704067205000)
	)
	seedTextSession := func(
		sessionID, question, answer string, offset int64,
	) string {
		t.Helper()
		created := timeCreated + offset
		updated := timeUpdated + offset
		oc.AddSession(t, sessionID, projectID, created, updated)
		userMessageID := sessionID + "-msg-u1"
		oc.AddMessage(t, userMessageID, sessionID, "user", created)
		oc.AddTextPart(
			t, sessionID+"-part-u1", sessionID, userMessageID,
			question, created,
		)
		if answer == "" {
			return ""
		}
		assistantMessageID := sessionID + "-msg-a1"
		oc.AddMessage(
			t, assistantMessageID, sessionID, "assistant", created+1,
		)
		oc.AddTextPart(
			t, sessionID+"-part-a1", sessionID, assistantMessageID,
			answer, created+1,
		)
		return assistantMessageID
	}

	syncPathsID := "oc-sqlite-sync-paths"
	seedTextSession(
		syncPathsID,
		"original sqlite question", "original sqlite answer", 0,
	)
	staleVersionID := "oc-sqlite-stale-version"
	staleAssistantMessageID := seedTextSession(
		staleVersionID,
		"stale version question", "stale version answer", 10,
	)
	sourceMtimeID := "oc-source-sqlite"
	seedTextSession(
		sourceMtimeID,
		"source mtime question", "source mtime answer", 20,
	)
	goodSessionID := "oc-sqlite-watch-good"
	seedTextSession(
		goodSessionID,
		"good original question", "good original answer", 30,
	)
	badSessionID := "oc-sqlite-watch-bad"
	seedTextSession(
		badSessionID,
		"bad original question", "", 40,
	)

	initialMtime := env.Engine.SourceMtime(t.Context(), "opencode:"+sourceMtimeID)
	require.Equal(t, (timeUpdated+20)*1_000_000, initialMtime, "initial source mtime")

	sourceUpdated := timeUpdated + 1020
	oc.UpdateSessionTime(t, sourceMtimeID, sourceUpdated)
	updatedMtime := env.Engine.SourceMtime(t.Context(), "opencode:"+sourceMtimeID)
	require.Equal(t, sourceUpdated*1_000_000, updatedMtime, "updated source mtime")

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 5,
		Synced:        5,
		Skipped:       0,
	})

	oc.ReplaceTextContent(
		t, syncPathsID,
		"updated sqlite question",
		"updated sqlite answer",
		timeCreated,
	)
	oc.UpdateSessionTime(t, syncPathsID, timeUpdated+1000)

	env.Engine.SyncPaths([]string{oc.Path})

	assertMessageContent(
		t, env.DB, "opencode:"+syncPathsID,
		"updated sqlite question",
		"updated sqlite answer",
	)

	oc.UpdateMessageData(t, staleAssistantMessageID, map[string]any{
		"role":    "assistant",
		"modelID": "claude-3-7-sonnet",
	})
	err := env.DB.SetSessionDataVersion(t.Context(),
		"opencode:"+staleVersionID, 0,
	)
	require.NoError(t, err, "SetSessionDataVersion")

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 0, stats.Failed, "SyncAll stats = %+v", stats)
	require.NotZero(t, stats.Synced, "SyncAll stats = %+v", stats)

	msgs := syncenv.FetchMessages(t, env.DB, "opencode:"+staleVersionID)
	assert.Equal(t, "claude-3-7-sonnet", msgs[1].Model)

	oc.ReplaceTextContent(
		t, goodSessionID,
		"good updated question",
		"good updated answer",
		timeCreated+30,
	)
	oc.UpdateSessionTime(t, goodSessionID, timeUpdated+1030)
	oc.UpdateSessionTime(t, badSessionID, timeUpdated+2040)
	oc.MustExec(
		t, "corrupt bad session message time",
		"UPDATE message SET time_created = ? WHERE id = ?",
		"broken-time", badSessionID+"-msg-u1",
	)

	env.Engine.SyncPaths([]string{oc.Path})

	assertMessageContent(
		t, env.DB, "opencode:"+goodSessionID,
		"good updated question",
		"good updated answer",
	)
	assertMessageContent(
		t, env.DB, "opencode:"+badSessionID,
		"bad original question",
	)
}

func TestSyncAllOpenCodeSQLiteFallbackPreservesStorageArchive(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-sqlite-bulk-preserve"
	storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Storage Archive Bulk",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-u1", "user",
		1704067200000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"hello storage", 1704067200000,
	)
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"storage archive answer", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	err := os.RemoveAll(
		filepath.Join(env.OpencodeDir, "storage"),
	)
	require.NoError(t, err, "remove storage tree")

	sqlite := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	sqlite.AddProject(t, "proj-1", "/home/user/code/myapp")
	sqlite.AddSession(
		t, sessionID, "proj-1",
		1704067200000, 1704067205000,
	)
	sqlite.AddMessage(
		t, "sqlite-msg-u1", sessionID, "user",
		1704067200000,
	)
	sqlite.AddTextPart(
		t, "sqlite-part-u1", sessionID, "sqlite-msg-u1",
		"hello sqlite fallback", 1704067200000,
	)

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 0, stats.Failed, "stats.Failed = %d, want 0", stats.Failed)
	require.Equal(t, 0, stats.Synced, "stats.Synced = %d, want 0", stats.Synced)

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"hello storage", "storage archive answer",
	)
}

func TestSyncPathsOpenCodeSQLiteDBEventIgnoresStaleSkipCache(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "proj-1", "/home/user/code/myapp")

	sessionID := "oc-sqlite-sync-paths-skip-cache"
	timeCreated := int64(1704067200000)
	timeUpdated := int64(1704067205000)

	oc.AddSession(
		t, sessionID, "proj-1",
		timeCreated, timeUpdated,
	)
	oc.AddMessage(
		t, "msg-u1", sessionID, "user", timeCreated,
	)
	oc.AddMessage(
		t, "msg-a1", sessionID, "assistant", timeCreated+1,
	)
	oc.AddTextPart(
		t, "part-u1", sessionID, "msg-u1",
		"original sqlite question", timeCreated,
	)
	oc.AddTextPart(
		t, "part-a1", sessionID, "msg-a1",
		"original sqlite answer", timeCreated+1,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	info, err := os.Stat(oc.Path)
	require.NoError(t, err, "stat opencode db")
	cachedMtime := info.ModTime()
	env.Engine.InjectSkipCache(map[string]int64{
		oc.Path: cachedMtime.UnixNano(),
	})

	oc.ReplaceTextContent(
		t, sessionID,
		"updated sqlite question",
		"updated sqlite answer",
		timeCreated,
	)
	oc.UpdateSessionTime(t, sessionID, timeUpdated+1000)
	require.NoError(t, os.Chtimes(oc.Path, cachedMtime, cachedMtime), "restore db mtime")

	env.Engine.SyncPaths([]string{oc.Path})

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"updated sqlite question",
		"updated sqlite answer",
	)
}

func TestSyncPathsOpenCodeStorageChildRetryWithoutSessionMtimeChange(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionPath := oc.AddSession(
		t, "global", "oc-storage-retry",
		"/home/user/code/myapp", "Retry Session",
		1704067200000, 1704067205000,
	)
	messagePath := filepath.Join(
		env.OpencodeDir, "storage", "message",
		"oc-storage-retry", "msg-u1.json",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(messagePath), 0o755), "mkdir message dir")
	err := os.WriteFile(
		messagePath, []byte(`{"id":"msg-u1"`), 0o644,
	)
	require.NoError(t, err, "write invalid message")

	env.Engine.SyncPaths([]string{messagePath})
	sess, err := env.DB.GetSession(
		t.Context(), "opencode:oc-storage-retry",
	)
	require.NoError(t, err, "GetSession")
	require.Nil(t, sess, "unexpected session after invalid child parse: %+v", sess)

	info, err := os.Stat(sessionPath)
	require.NoError(t, err, "stat session path")
	sessionMtime := info.ModTime().UnixNano()

	oc.AddMessage(
		t, "oc-storage-retry", "msg-u1", "user",
		1704067200000, nil,
	)
	oc.AddTextPart(
		t, "oc-storage-retry", "msg-u1", "part-u1",
		"hello after retry", 1704067200000,
	)
	err = os.Chtimes(
		sessionPath,
		time.Unix(0, sessionMtime),
		time.Unix(0, sessionMtime),
	)
	require.NoError(t, err, "restore session mtime")

	env.Engine.SyncPaths([]string{messagePath})

	assertMessageContent(
		t, env.DB, "opencode:oc-storage-retry",
		"hello after retry",
	)
}

func TestSyncPathsOpenCodeStorageChildUpdateAdvancesSessionMtime(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionPath := oc.AddSession(
		t, "global", "oc-storage-mtime",
		"/home/user/code/myapp", "Mtime Session",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, "oc-storage-mtime", "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := oc.AddTextPart(
		t, "oc-storage-mtime", "msg-a1", "part-a1",
		"initial reply", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	_, initialMtime, ok := env.DB.GetSessionFileInfo(t.Context(),
		"opencode:oc-storage-mtime",
	)
	require.True(t, ok, "expected initial session file_mtime")

	info, err := os.Stat(sessionPath)
	require.NoError(t, err, "stat session path")
	sessionMtime := info.ModTime().UnixNano()

	err = os.WriteFile(partPath, []byte(
		`{"id":"part-a1","sessionID":"oc-storage-mtime","messageID":"msg-a1","type":"text","text":"updated reply","time":{"created":1704067201000}}`,
	), 0o644)
	require.NoError(t, err, "rewrite part")
	// "initial reply" and "updated reply" are the same length. Windows can
	// keep the part mtime in one granule, so the storage-gate signature
	// matches and SyncPaths skips. Stamp a later mtime so the child is
	// visible even when the session JSON mtime is restored.
	setFileMtime(t, partPath, initialMtime+int64(time.Second))
	err = os.Chtimes(
		sessionPath,
		time.Unix(0, sessionMtime),
		time.Unix(0, sessionMtime),
	)
	require.NoError(t, err, "restore session mtime")
	ocProvider, ok := providers.New(parser.AgentOpenCode, parser.ProviderConfig{
		Roots:   []string{env.OpencodeDir},
		Machine: "local",
	})
	require.True(t, ok, "opencode provider available")
	ocSource, found, parseErr := ocProvider.FindSource(
		t.Context(),
		parser.FindSourceRequest{FullSessionID: "opencode:oc-storage-mtime"},
	)
	require.NoError(t, parseErr, "find opencode source after rewrite")
	require.True(t, found, "opencode source found after rewrite")
	ocOutcome, parseErr := ocProvider.Parse(t.Context(), parser.ParseRequest{
		Source:  ocSource,
		Machine: "local",
	})
	require.NoError(t, parseErr, "parse opencode source after rewrite")
	require.Len(t, ocOutcome.Results, 1, "parsed results after rewrite")
	parsedMsgs := ocOutcome.Results[0].Result.Messages
	require.Len(t, parsedMsgs, 1, "parsed messages after rewrite = %#v, want updated reply", parsedMsgs)
	require.Equal(t, "updated reply", parsedMsgs[0].Content,
		"parsed messages after rewrite = %#v, want updated reply", parsedMsgs)

	env.Engine.SyncPaths([]string{partPath})

	_, updatedMtime, ok := env.DB.GetSessionFileInfo(t.Context(),
		"opencode:oc-storage-mtime",
	)
	require.True(t, ok, "expected updated session file_mtime")
	require.Greater(t, updatedMtime, initialMtime, "updated file_mtime = %d, want > %d", updatedMtime, initialMtime)
	assertMessageContent(
		t, env.DB, "opencode:oc-storage-mtime",
		"updated reply",
	)
}

func TestSourceMtimeOpenCodeStorageIncludesChildFiles(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionPath := oc.AddSession(
		t, "global", "oc-source-mtime",
		"/home/user/code/myapp", "Source Mtime",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, "oc-source-mtime", "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := oc.AddTextPart(
		t, "oc-source-mtime", "msg-a1", "part-a1",
		"initial reply", 1704067201000,
	)

	initialMtime := env.Engine.SourceMtime(t.Context(), "opencode:oc-source-mtime")
	require.NotZero(t, initialMtime, "expected initial composite source mtime")

	info, err := os.Stat(sessionPath)
	require.NoError(t, err, "stat session path")
	sessionMtime := info.ModTime()
	future := time.Now().Add(2 * time.Second)

	err = os.WriteFile(partPath, []byte(
		`{"id":"part-a1","sessionID":"oc-source-mtime","messageID":"msg-a1","type":"text","text":"updated reply","time":{"created":1704067201000}}`,
	), 0o644)
	require.NoError(t, err, "rewrite part")
	require.NoError(t, os.Chtimes(partPath, future, future), "chtimes part")
	require.NoError(t, os.Chtimes(sessionPath, sessionMtime, sessionMtime), "restore session mtime")

	updatedMtime := env.Engine.SourceMtime(t.Context(), "opencode:oc-source-mtime")
	require.Greater(t, updatedMtime, initialMtime, "updated source mtime = %d, want > %d", updatedMtime, initialMtime)
}

func TestSourceMtimeOpenCodeStorageTracksChildRemoval(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	oc.AddSession(
		t, "global", "oc-source-remove",
		"/home/user/code/myapp", "Source Remove",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, "oc-source-remove", "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := oc.AddTextPart(
		t, "oc-source-remove", "msg-a1", "part-a1",
		"initial reply", 1704067201000,
	)

	initialMtime := env.Engine.SourceMtime(t.Context(), "opencode:oc-source-remove")
	require.NotZero(t, initialMtime, "expected initial composite source mtime")

	partDir := filepath.Dir(partPath)
	require.NoError(t, os.Remove(partPath), "remove part")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(partDir, future, future), "chtimes part dir")

	updatedMtime := env.Engine.SourceMtime(t.Context(), "opencode:oc-source-remove")
	require.Greater(t, updatedMtime, initialMtime, "updated source mtime = %d, want > %d", updatedMtime, initialMtime)
}

func TestSourceMtimeOpenCodeStorageTracksPartDirRemoval(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	oc.AddSession(
		t, "global", "oc-source-remove-dir",
		"/home/user/code/myapp", "Source Remove Dir",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, "oc-source-remove-dir", "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := oc.AddTextPart(
		t, "oc-source-remove-dir", "msg-a1", "part-a1",
		"initial reply", 1704067201000,
	)

	initialMtime := env.Engine.SourceMtime(t.Context(), "opencode:oc-source-remove-dir")
	require.NotZero(t, initialMtime, "expected initial composite source mtime")

	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.RemoveAll(filepath.Dir(partPath)), "remove part dir")
	partRoot := filepath.Join(
		env.OpencodeDir, "storage", "part",
	)
	require.NoError(t, os.Chtimes(partRoot, future, future), "chtimes part root")

	updatedMtime := env.Engine.SourceMtime(t.Context(), "opencode:oc-source-remove-dir")
	require.Greater(t, updatedMtime, initialMtime, "updated source mtime = %d, want > %d", updatedMtime, initialMtime)
}

func TestSourceMtimeOpenCodeStorageTracksMessageDirRemoval(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	oc.AddSession(
		t, "global", "oc-source-remove-message-dir",
		"/home/user/code/myapp", "Source Remove Message Dir",
		1704067200000, 1704067205000,
	)
	messagePath := oc.AddMessage(
		t, "oc-source-remove-message-dir", "msg-a1", "assistant",
		1704067201000, nil,
	)
	oc.AddTextPart(
		t, "oc-source-remove-message-dir", "msg-a1", "part-a1",
		"initial reply", 1704067201000,
	)

	initialMtime := env.Engine.SourceMtime(t.Context(),
		"opencode:oc-source-remove-message-dir",
	)
	require.NotZero(t, initialMtime, "expected initial composite source mtime")

	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.RemoveAll(filepath.Dir(messagePath)), "remove message dir")
	messageRoot := filepath.Join(
		env.OpencodeDir, "storage", "message",
	)
	require.NoError(t, os.Chtimes(messageRoot, future, future), "chtimes message root")

	updatedMtime := env.Engine.SourceMtime(t.Context(),
		"opencode:oc-source-remove-message-dir",
	)
	require.Greater(t, updatedMtime, initialMtime, "updated source mtime = %d, want > %d", updatedMtime, initialMtime)
}

func TestOpenCodeHybridRootSyncsSQLiteSessions(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	storage.AddSession(
		t, "global", "oc-hybrid-storage",
		"/home/user/code/storage-app", "Hybrid Storage",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, "oc-hybrid-storage", "msg-a1", "assistant",
		1704067201000, nil,
	)
	storage.AddTextPart(
		t, "oc-hybrid-storage", "msg-a1", "part-a1",
		"storage reply", 1704067201000,
	)

	const duplicateID = "oc-hybrid-dup"
	storage.AddSession(
		t, "global", duplicateID,
		"/home/user/code/storage-app", "Hybrid Dup",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, duplicateID, "msg-storage-a1", "assistant",
		1704067201000, nil,
	)
	storage.AddTextPart(
		t, duplicateID, "msg-storage-a1", "part-storage-a1",
		"canonical storage reply", 1704067201000,
	)

	sqlite := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	sqlite.AddProject(t, "proj-1", "/home/user/code/sqlite-app")
	sqlite.AddProject(t, "proj-2", "/home/user/code/storage-app")
	sessionID := "oc-hybrid-sqlite"
	timeCreated := int64(1704067200000)
	timeUpdated := int64(1704067205000)
	sqlite.AddSession(
		t, sessionID, "proj-1",
		timeCreated, timeUpdated,
	)
	sqlite.AddMessage(
		t, "sqlite-msg-u1", sessionID, "user", timeCreated,
	)
	sqlite.AddMessage(
		t, "sqlite-msg-a1", sessionID, "assistant", timeCreated+1,
	)
	sqlite.AddTextPart(
		t, "sqlite-part-u1", sessionID, "sqlite-msg-u1",
		"original sqlite question", timeCreated,
	)
	sqlite.AddTextPart(
		t, "sqlite-part-a1", sessionID, "sqlite-msg-a1",
		"original sqlite answer", timeCreated+1,
	)
	// The duplicate SQLite row is much newer so that the storage transcript
	// wins because of the duplicate-ID filter, not because of mtime ordering.
	duplicateUpdated := int64(1804067200000)
	sqlite.AddSession(
		t, duplicateID, "proj-2",
		timeCreated, duplicateUpdated,
	)
	sqlite.AddMessage(
		t, "dup-sqlite-msg-u1", duplicateID, "user", timeCreated,
	)
	sqlite.AddMessage(
		t, "dup-sqlite-msg-a1", duplicateID, "assistant", timeCreated+1,
	)
	sqlite.AddTextPart(
		t, "dup-sqlite-part-u1", duplicateID, "dup-sqlite-msg-u1",
		"stale sqlite question", timeCreated,
	)
	sqlite.AddTextPart(
		t, "dup-sqlite-part-a1", duplicateID, "dup-sqlite-msg-a1",
		"stale sqlite answer", timeCreated+1,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 3,
		Synced:        3,
		Skipped:       0,
	})

	assertMessageContent(
		t, env.DB, "opencode:oc-hybrid-storage",
		"storage reply",
	)
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"original sqlite question",
		"original sqlite answer",
	)
	assertMessageContent(
		t, env.DB, "opencode:"+duplicateID,
		"canonical storage reply",
	)

	virtualPath := opencode.OpenCodeSQLiteVirtualPath(sqlite.Path, sessionID)
	assert.Equal(t, virtualPath, env.Engine.FindSourceFile(t.Context(), "opencode:"+sessionID))
	assert.Equal(t, timeUpdated*1_000_000, env.Engine.SourceMtime(t.Context(), "opencode:"+sessionID))
	duplicateStoragePath := filepath.Join(
		env.OpencodeDir, "storage", "session", "global",
		duplicateID+".json",
	)
	assert.Equal(t, duplicateStoragePath, env.Engine.FindSourceFile(t.Context(), "opencode:"+duplicateID))

	sqlite.ReplaceTextContent(
		t, sessionID,
		"updated by sync paths",
		"updated sqlite answer",
		timeCreated,
	)
	sqlite.UpdateSessionTime(t, sessionID, timeUpdated+1000)
	env.Engine.SyncPaths([]string{sqlite.Path})
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"updated by sync paths",
		"updated sqlite answer",
	)

	sqlite.ReplaceTextContent(
		t, sessionID,
		"updated by single sync",
		"updated sqlite answer again",
		timeCreated,
	)
	sqlite.UpdateSessionTime(t, sessionID, timeUpdated+2000)
	require.NoError(t, env.Engine.SyncSingleSession("opencode:"+sessionID), "SyncSingleSession")
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"updated by single sync",
		"updated sqlite answer again",
	)

	sqlite.ReplaceTextContent(
		t, duplicateID,
		"newer stale sqlite question",
		"newer stale sqlite answer",
		timeCreated,
	)
	sqlite.UpdateSessionTime(t, duplicateID, duplicateUpdated+1000)
	env.Engine.SyncPaths([]string{sqlite.Path})
	assertMessageContent(
		t, env.DB, "opencode:"+duplicateID,
		"canonical storage reply",
	)
}

// TestOpenCodeHybridUnshadowedSQLiteSessionParsesAfterStorageRemoval pins
// the container gate against hybrid shadow removal: a SQLite row hidden by
// a same-ID storage JSON during the verified pass becomes discoverable when
// the storage copy is deleted, while the DB — and so its trusted state — is
// untouched. The newly exposed row must be parsed and take over the
// session, not gate-skipped as part of an unchanged container.
func TestOpenCodeHybridUnshadowedSQLiteSessionParsesAfterStorageRemoval(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	const sessionID = "oc-unshadow"
	sessionPath := storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/app", "Unshadow",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-s1", "assistant", 1704067201000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-s1", "part-s1",
		"storage canonical reply", 1704067201000,
	)
	// The archived storage session's mtime is a composite over the storage
	// tree's files and directories; backdate the whole tree so the SQLite
	// copy's updated time is comparably newer.
	storageMtime := time.UnixMilli(1704067205000)
	require.NoError(t, filepath.WalkDir(
		filepath.Join(env.OpencodeDir, "storage"),
		func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Chtimes(p, storageMtime, storageMtime)
		},
	), "backdate storage tree")

	// The SQLite copy is newer than the storage copy from the start, so
	// once exposed it must supersede the preserved storage archive; while
	// the storage JSON exists, the same-ID shadow keeps the row out of
	// discovery regardless of recency.
	sqlite := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	sqlite.AddProject(t, "proj-1", "/home/user/code/app")
	sqlite.AddSession(t, sessionID, "proj-1", 1704067200000, 1704067299000)
	sqlite.AddMessage(t, "msg-q1", sessionID, "user", 1704067200000)
	sqlite.AddTextPart(
		t, "part-q1", sessionID, "msg-q1",
		"sqlite only question", 1704067200000,
	)
	// A second, unshadowed row makes the verified pass discover the
	// container at all — a fully shadowed container is never promoted, so
	// only this row's presence puts the container's trust on the line.
	const otherID = "oc-unshadow-other"
	sqlite.AddSession(t, otherID, "proj-1", 1704067200000, 1704067205000)
	sqlite.AddMessage(t, "msg-o1", otherID, "user", 1704067200000)
	sqlite.AddTextPart(
		t, "part-o1", otherID, "msg-o1",
		"other sqlite question", 1704067200000,
	)

	// The verified pass sees the storage copy and the unshadowed SQLite
	// row; the shadowed row stays out of discovery, and the container is
	// promoted to trusted with only the unshadowed row verified.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2,
		Synced:        2,
	})
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID, "storage canonical reply",
	)

	// Removing the storage copy exposes the SQLite row without touching
	// the DB, so the container still matches its trusted state.
	require.NoError(t, os.Remove(sessionPath), "remove session json")
	require.NoError(t, os.RemoveAll(filepath.Join(
		env.OpencodeDir, "storage", "message", sessionID,
	)), "remove message dir")
	require.NoError(t, os.RemoveAll(filepath.Join(
		env.OpencodeDir, "storage", "part", "msg-s1",
	)), "remove part dir")

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2,
		Synced:        1,
		Skipped:       1,
	})
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID, "sqlite only question",
	)
	virtualPath := opencode.OpenCodeSQLiteVirtualPath(sqlite.Path, sessionID)
	assert.Equal(t, virtualPath,
		env.Engine.FindSourceFile(t.Context(), "opencode:"+sessionID),
		"the session must now resolve to the SQLite source")
}

// TestOpenCodeHybridFullyShadowedContainerDropsStaleTrust pins the
// shadow-then-unshadow cycle with no other rows: a verified SQLite-only
// session gets shadowed by a later storage JSON, so the next full sync
// discovers no SQLite sources at all for the container. That pass must
// drop the container's trusted entry — otherwise the stale session set
// still matches once the storage JSON is removed again (the DB never
// changed), and the re-exposed row is gate-skipped instead of parsed.
func TestOpenCodeHybridFullyShadowedContainerDropsStaleTrust(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	const sessionID = "oc-reshadow"
	sqlite := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	sqlite.AddProject(t, "proj-1", "/home/user/code/app")
	sqlite.AddSession(t, sessionID, "proj-1", 1704067200000, 1704067299000)
	sqlite.AddMessage(t, "msg-q1", sessionID, "user", 1704067200000)
	sqlite.AddTextPart(
		t, "part-q1", sessionID, "msg-q1",
		"sqlite canonical question", 1704067200000,
	)

	// The verified pass sees only the SQLite row and trusts the container.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID, "sqlite canonical question",
	)

	// A storage JSON appears for the same session and shadows the row;
	// this full sync discovers no SQLite sources for the container.
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	sessionPath := storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/app", "Reshadow",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-s1", "assistant", 1704067201000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-s1", "part-s1",
		"storage interim reply", 1704067201000,
	)
	// Backdate the storage tree so the SQLite copy stays comparably newer
	// (the archived session mtime is a composite over files and dirs).
	storageMtime := time.UnixMilli(1704067205000)
	require.NoError(t, filepath.WalkDir(
		filepath.Join(env.OpencodeDir, "storage"),
		func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Chtimes(p, storageMtime, storageMtime)
		},
	), "backdate storage tree")

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID, "storage interim reply",
	)

	// The storage copy disappears again; the DB never changed, so a stale
	// trusted entry from the first pass would still match and gate-skip
	// the re-exposed, newer row.
	require.NoError(t, os.Remove(sessionPath), "remove session json")
	require.NoError(t, os.RemoveAll(filepath.Join(
		env.OpencodeDir, "storage", "message", sessionID,
	)), "remove message dir")
	require.NoError(t, os.RemoveAll(filepath.Join(
		env.OpencodeDir, "storage", "part", "msg-s1",
	)), "remove part dir")

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID, "sqlite canonical question",
	)
}

// TestOpenCodeHybridWatcherShadowCycleDropsRowTrust pins the watcher-path
// shadow/unshadow cycle: a storage JSON for a trusted SQLite row arrives
// via a changed-path sync (which replaces the archived row but never
// re-promotes containers) and disappears again before any full pass
// observes the shadowed state. Processing the storage session must drop
// the row's trusted membership, or the next full pass — container state
// unchanged, membership still verified — would gate-skip the re-exposed
// row forever and the archive would keep the interim storage copy.
func TestOpenCodeHybridWatcherShadowCycleDropsRowTrust(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	const sessionID = "oc-watcher-shadow"
	sqlite := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	sqlite.AddProject(t, "proj-1", "/home/user/code/app")
	sqlite.AddSession(t, sessionID, "proj-1", 1704067200000, 1704067299000)
	sqlite.AddMessage(t, "msg-q1", sessionID, "user", 1704067200000)
	sqlite.AddTextPart(
		t, "part-q1", sessionID, "msg-q1",
		"sqlite canonical question", 1704067200000,
	)

	// The verified pass trusts the container with the row's membership.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})

	// A storage JSON for the same session arrives and is synced through
	// the watcher's changed-path pass, replacing the archived row.
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	sessionPath := storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/app", "Watcher Shadow",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-s1", "assistant", 1704067201000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-s1", "part-s1",
		"storage interim reply", 1704067201000,
	)
	storageMtime := time.UnixMilli(1704067205000)
	require.NoError(t, filepath.WalkDir(
		filepath.Join(env.OpencodeDir, "storage"),
		func(p string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Chtimes(p, storageMtime, storageMtime)
		},
	), "backdate storage tree")
	env.Engine.SyncPaths([]string{sessionPath})
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID, "storage interim reply",
	)

	// The storage copy disappears again without the watcher observing it
	// and without any full pass having seen the shadowed state; the DB
	// never changed.
	require.NoError(t, os.Remove(sessionPath), "remove session json")
	require.NoError(t, os.RemoveAll(filepath.Join(
		env.OpencodeDir, "storage", "message", sessionID,
	)), "remove message dir")
	require.NoError(t, os.RemoveAll(filepath.Join(
		env.OpencodeDir, "storage", "part", "msg-s1",
	)), "remove part dir")

	// The full pass must re-verify the re-exposed row: it is newer than
	// the interim storage archive and takes the session back.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID, "sqlite canonical question",
	)
}

// TestFindSourceFileSkipsHybridRootMissingSession covers the
// multi-root shadowing case: an early hybrid root with an
// opencode.db that lacks the requested session must not shadow a
// later pure-storage root that contains it. Without the
// session-existence gate in the OpenCode-format source lookup, the
// engine would return a virtual SQLite path pointing at the wrong DB.
func TestFindSourceFileSkipsHybridRootMissingSession(t *testing.T) {
	t.Parallel()
	hybridRoot := t.TempDir()
	storageRoot := t.TempDir()
	err := os.MkdirAll(
		filepath.Join(hybridRoot, "storage", "session", "global"),
		0o755,
	)
	require.NoError(t, err, "mkdir hybrid storage")
	err = os.MkdirAll(
		filepath.Join(storageRoot, "storage", "session", "global"),
		0o755,
	)
	require.NoError(t, err, "mkdir storage root")

	hybridDB := syncenv.CreateOpenCodeDB(t, hybridRoot)
	hybridDB.AddProject(t, "proj-x", "/tmp/x")
	hybridDB.AddSession(
		t, "oc-only-in-hybrid-db", "proj-x",
		1704067200000, 1704067205000,
	)

	const wantedID = "oc-real-in-storage"
	storage := syncenv.CreateOpenCodeStorageFixture(t, storageRoot)
	storage.AddSession(
		t, "global", wantedID,
		"/home/user/code/realapp", "Real Storage",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, wantedID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	storage.AddTextPart(
		t, wantedID, "msg-a1", "part-a1",
		"real storage reply", 1704067201000,
	)

	env := syncenv.Setup(
		t,
		WithOpenCodeDirs([]string{hybridRoot, storageRoot}),
	)
	wantPath := filepath.Join(
		storageRoot, "storage", "session", "global",
		wantedID+".json",
	)
	require.Equal(t, wantPath, env.Engine.FindSourceFile(t.Context(), "opencode:"+wantedID), "FindSourceFile() = ..., want %q (hybrid root must not shadow)", wantPath)
}

func TestKiloStorageRewriteReplacesMessages(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.KiloDir)
	const sessionID = "kilo-storage-rewrite"
	storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/kilo-app", "Kilo Rewrite",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"initial kilo reply", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	assertMessageContent(
		t, env.DB, "kilo:"+sessionID, "initial kilo reply",
	)

	storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"rewritten kilo reply", 1704067201000,
	)
	changed := time.Unix(1804067200, 0)
	require.NoError(t, os.Chtimes(partPath, changed, changed))
	env.Engine.SyncPaths([]string{partPath})

	assertMessageContent(
		t, env.DB, "kilo:"+sessionID, "rewritten kilo reply",
	)
}

// TestMiMoCodeSessionDiffStorageWatcherEvents drives MiMoCode indexing
// purely through SyncPaths watcher events so the path classifier is the
// only route into the DB. The session JSON lives under
// storage/session_diff, so classification must use the resolved session
// subdir rather than the default storage/session. The follow-up part
// rewrite exercises the message/part classification branch, which
// resolves the session file under session_diff to advance the message.
func TestMiMoCodeSessionDiffStorageWatcherEvents(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentMiMoCode)
	storage := createMiMoCodeStorageFixture(t, env.MimocodeDir)
	const sessionID = "mimo-storage-watch"
	sessionPath := storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/mimo-app", "MiMoCode Watch",
		1704067200000, 1704067205000,
	)
	require.Contains(t, sessionPath,
		filepath.Join("storage", "session_diff"),
		"session JSON must live under storage/session_diff")
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"initial mimo reply", 1704067201000,
	)

	// A session-JSON create event under storage/session_diff must
	// classify and index the session without any prior full sync.
	env.Engine.SyncPaths([]string{sessionPath})
	assertSessionProject(t, env.DB, "mimocode:"+sessionID, "mimo_app")
	assertMessageContent(
		t, env.DB, "mimocode:"+sessionID, "initial mimo reply",
	)

	storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"rewritten mimo reply", 1704067201000,
	)
	changed := time.Unix(1804067200, 0)
	require.NoError(t, os.Chtimes(partPath, changed, changed))
	env.Engine.SyncPaths([]string{partPath})

	assertMessageContent(
		t, env.DB, "mimocode:"+sessionID, "rewritten mimo reply",
	)
}

// TestSyncPathsMiMoCodeStorageIgnoresStaleSessionSkipCache covers the
// ShouldCacheSkip change: a MiMoCode session JSON under
// storage/session_diff must never be skip-cached by its own mtime,
// because its content depends on message/part files that change
// independently. With the session subdir hard-coded to storage/session,
// ShouldCacheSkip would treat the session_diff file as cacheable, and a
// stale skip-cache entry at an unchanged session mtime would suppress a
// child-driven update.
func TestSyncPathsMiMoCodeStorageIgnoresStaleSessionSkipCache(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentMiMoCode)
	storage := createMiMoCodeStorageFixture(t, env.MimocodeDir)
	const sessionID = "mimo-storage-skip-cache"
	sessionPath := storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/mimo-app", "MiMoCode Skip Cache",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"initial mimo reply", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	assertMessageContent(
		t, env.DB, "mimocode:"+sessionID, "initial mimo reply",
	)

	// Seed the skip cache for the session file at its current mtime.
	info, err := os.Stat(sessionPath)
	require.NoError(t, err, "stat session path")
	sessionMtime := info.ModTime()
	env.Engine.InjectSkipCache(map[string]int64{
		sessionPath: sessionMtime.UnixNano(),
	})

	// Rewrite the part while holding the session JSON mtime constant,
	// so a stale skip-cache entry keyed on the session path would
	// suppress the update if session files were treated as cacheable.
	storage.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"rewritten mimo reply", 1704067201000,
	)
	require.NoError(t,
		os.Chtimes(sessionPath, sessionMtime, sessionMtime),
		"restore session mtime")

	env.Engine.SyncPaths([]string{partPath})

	assertMessageContent(
		t, env.DB, "mimocode:"+sessionID, "rewritten mimo reply",
	)
}

func TestKiloPreservesStorageArchiveAgainstSQLiteFallback(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKilo)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.KiloDir)
	const sessionID = "kilo-hybrid-preserve"
	storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/kilo-app", "Kilo Preserve",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-storage-a1", "assistant",
		1704067201000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-storage-a1", "part-storage-a1",
		"canonical kilo storage reply", 1704067201000,
	)

	sqlite := syncenv.CreateKiloDB(t, env.KiloDir)
	sqlite.AddProject(t, "proj-1", "/home/user/code/kilo-app")
	sqlite.AddSession(
		t, sessionID, "proj-1",
		1704067200000, 1704067201000,
	)
	sqlite.AddMessage(
		t, "sqlite-msg-a1", sessionID, "assistant",
		1704067201000,
	)
	sqlite.AddTextPart(
		t, "sqlite-part-a1", sessionID, "sqlite-msg-a1",
		"older sqlite fallback reply", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
	})
	assertMessageContent(
		t, env.DB, "kilo:"+sessionID,
		"canonical kilo storage reply",
	)

	storageSessionPath := filepath.Join(
		env.KiloDir, "storage", "session", "global",
		sessionID+".json",
	)
	require.NoError(t, os.Remove(storageSessionPath))
	env.Engine.SyncPaths([]string{sqlite.Path})

	assertMessageContent(
		t, env.DB, "kilo:"+sessionID,
		"canonical kilo storage reply",
	)
}

func TestSyncAllSinceOpenCodeStoragePicksUpUsagePartUpdate(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionPath := oc.AddSession(
		t, "global", "oc-since-usage-part",
		"/home/user/code/myapp", "Since Usage Part",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, "oc-since-usage-part", "msg-a1", "assistant",
		1704067201000, map[string]any{
			"modelID": "Gemini 3.5 Flash (High)",
		},
	)
	oc.AddTextPart(
		t, "oc-since-usage-part", "msg-a1", "part-a1",
		"initial reply", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	cutoff := time.Now()
	info, err := os.Stat(sessionPath)
	require.NoError(t, err, "stat session path")
	sessionMtime := info.ModTime()
	future := cutoff.Add(2 * time.Second)

	usagePartPath := oc.WriteJSON(t, filepath.Join(
		env.OpencodeDir, "storage", "part", "msg-a1", "part-finish.json",
	), map[string]any{
		"id":        "part-finish",
		"sessionID": "oc-since-usage-part",
		"messageID": "msg-a1",
		"type":      "step-finish",
		"tokens": map[string]any{
			"input":  123,
			"output": 45,
			"cache": map[string]any{
				"read":  67,
				"write": 89,
			},
		},
		"time": map[string]any{
			"created": int64(1704067201000),
		},
	})
	require.NoError(t, os.Chtimes(usagePartPath, future, future), "chtimes usage part")
	require.NoError(t, os.Chtimes(sessionPath, sessionMtime, sessionMtime), "restore session mtime")

	// Composite freshness includes the part file, so the part-only edit is
	// fresh relative to the cutoff and re-syncs the updated reply.
	stats := env.Engine.SyncAllSince(t.Context(), cutoff, nil)
	require.Equal(t, 1, stats.Synced, "SyncAllSince synced = %d, want 1", stats.Synced)

	daily, err := env.DB.GetDailyUsage(t.Context(), usagedb.UsageFilter{
		From:     "2024-01-01",
		To:       "2024-01-01",
		Timezone: "UTC",
	})
	require.NoError(t, err, "GetDailyUsage")
	require.Len(t, daily.Daily, 1, "daily rows")
	assert.Equal(t, 123, daily.Totals.InputTokens)
	assert.Equal(t, 45, daily.Totals.OutputTokens)
	assert.Equal(t, 67, daily.Totals.CacheReadTokens)
	assert.Equal(t, 89, daily.Totals.CacheCreationTokens)
	assert.Equal(t, []string{"Gemini 3.5 Flash (High)"}, daily.Daily[0].ModelsUsed)
}

// TestSyncAllOpenCodeStorageReparsesUnchangedSessionsIdempotently covers a
// re-sync of an unchanged OpenCode storage session. OpenCode is
// provider-authoritative, so a full SyncAll re-parses the source through
// the provider facade rather than taking the legacy DB-mtime skip; the
// re-parse must be idempotent and keep the same content.
func TestSyncAllOpenCodeStorageReparsesUnchangedSessionsIdempotently(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	oc.AddSession(
		t, "global", "oc-skip-unchanged",
		"/home/user/code/myapp", "Skip Unchanged",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, "oc-skip-unchanged", "msg-a1", "assistant",
		1704067201000, nil,
	)
	oc.AddTextPart(
		t, "oc-skip-unchanged", "msg-a1", "part-a1",
		"stable reply", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.TotalSessions, "SyncAll stats = %+v", stats)
	require.Equal(t, 0, stats.Failed, "SyncAll stats = %+v", stats)
	assertMessageContent(
		t, env.DB, "opencode:oc-skip-unchanged", "stable reply",
	)
}

func TestSyncAllOpenCodeStorageMissingMessagePreservesArchive(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionPath := oc.AddSession(
		t, "global", "oc-missing-message",
		"/home/user/code/myapp", "Missing Message",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, "oc-missing-message", "msg-u1", "user",
		1704067200000, nil,
	)
	oc.AddTextPart(
		t, "oc-missing-message", "msg-u1", "part-u1",
		"question", 1704067200000,
	)
	messagePath := oc.AddMessage(
		t, "oc-missing-message", "msg-a1", "assistant",
		1704067201000, nil,
	)
	oc.AddTextPart(
		t, "oc-missing-message", "msg-a1", "part-a1",
		"answer", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	require.NoError(t, os.Remove(messagePath), "remove message file")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sessionPath, future, future), "touch session path")

	env.Engine.SyncAll(t.Context(), nil)

	assertMessageContent(
		t, env.DB, "opencode:oc-missing-message",
		"question", "answer",
	)
}

func TestSyncAllUsageOnlyOpenCodeMissingUsageMessagePreservesArchive(
	t *testing.T,
) {
	t.Parallel()
	opencodeDir := t.TempDir()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {opencodeDir},
		},
		Machine: "local", ArchiveContent: config.ArchiveContentUsage,
	})
	t.Cleanup(engine.Close)
	oc := syncenv.CreateOpenCodeStorageFixture(t, opencodeDir)

	const sessionID = "oc-usage-only-missing-message"
	sessionPath := oc.AddSession(
		t, "global", sessionID, "/workspace/project", "Usage archive",
		1704067200000, 1704067205000,
	)
	addMessage := func(
		messageID, role string, created int64, input, output int,
	) string {
		path := oc.AddMessage(
			t, sessionID, messageID, role, created,
			map[string]any{"modelID": "gpt-5.2-codex"},
		)
		oc.AddTextPart(
			t, sessionID, messageID, "text-"+messageID,
			role+" content", created,
		)
		if role == "assistant" {
			oc.WriteJSON(t, filepath.Join(
				opencodeDir, "storage", "part", messageID,
				"usage-"+messageID+".json",
			), map[string]any{
				"id": "usage-" + messageID, "sessionID": sessionID,
				"messageID": messageID, "type": "step-finish",
				"tokens": map[string]any{"input": input, "output": output},
				"time":   map[string]any{"created": created + 1},
			})
		}
		return path
	}
	addMessage("msg-u1", "user", 1704067200000, 0, 0)
	addMessage("msg-a1", "assistant", 1704067201000, 100, 10)
	addMessage("msg-u2", "user", 1704067202000, 0, 0)
	missingPath := addMessage(
		"msg-a2", "assistant", 1704067203000, 200, 20,
	)

	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	before, err := database.GetSessionUsage(
		t.Context(), "opencode:"+sessionID, true,
	)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.Equal(t, 30, before.TotalOutputTokens)
	storedMessages, err := database.GetAllMessages(
		t.Context(), "opencode:"+sessionID,
	)
	require.NoError(t, err)
	require.Len(t, storedMessages, 2)
	require.Equal(t, []int{1, 3}, []int{
		storedMessages[0].Ordinal, storedMessages[1].Ordinal,
	}, "usage-only storage should expose the sparse ordinal shape")

	missingDir := t.TempDir()
	require.NoError(t, os.Rename(
		missingPath, filepath.Join(missingDir, filepath.Base(missingPath)),
	))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sessionPath, future, future))
	engine.SyncAll(t.Context(), nil)

	after, err := database.GetSessionUsage(
		t.Context(), "opencode:"+sessionID, true,
	)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, before, after,
		"a partial OpenCode source cannot replace retained usage rows")
}

func TestSyncAllUsageOnlyOpenCodeUpdatesLegacyMessageIdentity(t *testing.T) {
	t.Parallel()
	opencodeDir := t.TempDir()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentOpenCode: {opencodeDir},
		},
		Machine: "local", ArchiveContent: config.ArchiveContentUsage,
	})
	t.Cleanup(engine.Close)
	oc := syncenv.CreateOpenCodeStorageFixture(t, opencodeDir)
	const sessionID = "oc-legacy-usage"
	sessionPath := oc.AddSession(t, "global", sessionID,
		"/workspace/project", "Usage archive", 1704067200000, 1704067205000)
	oc.AddMessage(t, sessionID, "msg-user", "user", 1704067200000, nil)
	oc.AddTextPart(t, sessionID, "msg-user", "text-user", "question", 1704067200000)
	writeAssistant := func(output int) {
		oc.AddMessage(t, sessionID, "msg-assistant", "assistant", 1704067201000,
			map[string]any{
				"modelID": "gpt-5.2-codex",
				"tokens":  map[string]any{"input": 100, "output": output},
			})
		oc.AddTextPart(t, sessionID, "msg-assistant", "text-assistant", "answer", 1704067201000)
	}
	writeAssistant(10)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	messages, err := database.GetAllMessages(t.Context(), "opencode:"+sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Equal(t, 1, messages[0].Ordinal, "user rows are absent from the usage archive")
	// Released parsers did not store OpenCode message IDs. Preserve the
	// sparse ordinal and usage while reproducing that persisted shape.
	messages[0].SourceUUID = ""
	require.NoError(t, database.ReplaceSessionMessages(t.Context(), "opencode:"+sessionID, messages))

	writeAssistant(25)
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sessionPath, future, future))
	engine.SyncAll(t.Context(), nil)

	usage, err := database.GetSessionUsage(t.Context(), "opencode:"+sessionID, true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, 25, usage.TotalOutputTokens, "a complete rewritten source replaces legacy usage")
	messages, err = database.GetAllMessages(t.Context(), "opencode:"+sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "msg-assistant", messages[0].SourceUUID, "the rewrite stores the source identity")
}

func TestSyncAllOpenCodeStoragePreservesLegacySQLiteArchive(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	sqlite := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	sqlite.AddProject(t, "proj-1", "/home/user/code/myapp")

	sessionID := "oc-storage-upgrade-legacy"
	timeCreated := int64(1704067200000)
	timeUpdated := int64(1704067205000)

	sqlite.AddSession(
		t, sessionID, "proj-1",
		timeCreated, timeUpdated,
	)
	sqlite.AddMessage(
		t, "msg-u1", sessionID, "user", timeCreated,
	)
	sqlite.AddMessage(
		t, "msg-a1", sessionID, "assistant", timeCreated+1,
	)
	sqlite.AddTextPart(
		t, "part-u1", sessionID, "msg-u1",
		"legacy sqlite question", timeCreated,
	)
	sqlite.AddTextPart(
		t, "part-a1", sessionID, "msg-a1",
		"legacy sqlite answer", timeCreated+1,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)
	storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Storage Upgrade",
		timeCreated, timeUpdated+1000,
	)
	storage.AddMessage(
		t, sessionID, "msg-u1", "user",
		timeCreated, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"legacy sqlite question", timeCreated,
	)

	env.Engine.SyncAll(t.Context(), nil)

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"legacy sqlite question",
		"legacy sqlite answer",
	)
}

func TestSyncAllOpenCodeStorageMissingPartDirPreservesArchive(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionPath := oc.AddSession(
		t, "global", "oc-missing-part",
		"/home/user/code/myapp", "Missing Part",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, "oc-missing-part", "msg-u1", "user",
		1704067200000, nil,
	)
	partPath := oc.AddTextPart(
		t, "oc-missing-part", "msg-u1", "part-u1",
		"question", 1704067200000,
	)
	oc.AddMessage(
		t, "oc-missing-part", "msg-a1", "assistant",
		1704067201000, nil,
	)
	oc.AddTextPart(
		t, "oc-missing-part", "msg-a1", "part-a1",
		"answer", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	require.NoError(t, os.RemoveAll(filepath.Dir(partPath)), "remove part dir")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sessionPath, future, future), "touch session path")

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 0, stats.Failed, "stats.Failed = %d, want 0", stats.Failed)
	require.Equal(t, 0, stats.Synced, "stats.Synced = %d, want 0", stats.Synced)

	assertMessageContent(
		t, env.DB, "opencode:oc-missing-part",
		"question", "answer",
	)
}

func TestSyncSingleSessionOpenCodeStorageMissingMessagePreservesArchive(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-missing-message-single"
	sessionPath := oc.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Missing Message Single",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, sessionID, "msg-u1", "user",
		1704067200000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"question", 1704067200000,
	)
	messagePath := oc.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"answer", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	require.NoError(t, os.Remove(messagePath), "remove message file")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sessionPath, future, future), "touch session path")

	err := env.Engine.SyncSingleSession(
		"opencode:" + sessionID,
	)
	require.NoError(t, err, "SyncSingleSession")

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"question", "answer",
	)
}

func TestSyncSingleSessionOpenCodeStoragePreservedUpdateDoesNotEmit(
	t *testing.T,
) {
	t.Parallel()
	em := &syncfixture.Emitter{}
	env := syncenv.Setup(t, WithEmitter(em))
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-missing-message-no-emit"
	sessionPath := oc.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Missing Message No Emit",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, sessionID, "msg-u1", "user",
		1704067200000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"question", 1704067200000,
	)
	messagePath := oc.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"answer", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	em.Reset()

	require.NoError(t, os.Remove(messagePath), "remove message file")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sessionPath, future, future), "touch session path")

	err := env.Engine.SyncSingleSession(
		"opencode:" + sessionID,
	)
	require.NoError(t, err, "SyncSingleSession")

	assert.Empty(t, em.Scopes(), "expected no emissions for preserved update")
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"question", "answer",
	)
}

func TestSyncPathsOpenCodeStorageMissingMessagePreservesArchive(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-missing-message-paths"
	oc.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Missing Message Paths",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, sessionID, "msg-u1", "user",
		1704067200000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"question", 1704067200000,
	)
	messagePath := oc.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"answer", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	require.NoError(t, os.Remove(messagePath), "remove message file")

	env.Engine.SyncPaths([]string{messagePath})

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"question", "answer",
	)
}

func TestSyncPathsOpenCodeStoragePreservedUpdateDoesNotEmitOrCountSynced(
	t *testing.T,
) {
	t.Parallel()
	em := &syncfixture.Emitter{}
	env := syncenv.Setup(t, WithEmitter(em))
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-missing-message-paths-no-emit"
	oc.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Missing Message Paths No Emit",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, sessionID, "msg-u1", "user",
		1704067200000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"question", 1704067200000,
	)
	messagePath := oc.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"answer", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	em.Reset()

	require.NoError(t, os.Remove(messagePath), "remove message file")

	env.Engine.SyncPaths([]string{messagePath})

	assert.Empty(t, em.Scopes(), "expected no emissions for preserved SyncPaths update")
	stats := env.Engine.LastSyncStats()
	require.Equal(t, 0, stats.Synced, "LastSyncStats().Synced = %d, want 0", stats.Synced)
	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"question", "answer",
	)
}

func TestSyncPathsOpenCodeStorageMissingPartDirPreservesArchive(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-missing-part-paths"
	oc.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Missing Part Paths",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, sessionID, "msg-u1", "user",
		1704067200000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"question", 1704067200000,
	)
	messagePath := oc.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	partPath := oc.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"answer", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	require.NoError(t, os.RemoveAll(filepath.Dir(partPath)), "remove part dir")

	env.Engine.SyncPaths([]string{messagePath})

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"question", "answer",
	)
}

func TestSyncSingleSessionOpenCodeStorageMissingPartPreservesArchive(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-missing-part-single"
	sessionPath := oc.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Missing Part Single",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	part1Path := oc.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"first part", 1704067201000,
	)
	oc.AddTextPart(
		t, sessionID, "msg-a1", "part-a2",
		"second part", 1704067201001,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	require.NoError(t, os.Remove(part1Path), "remove part file")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sessionPath, future, future), "touch session path")

	err := env.Engine.SyncSingleSession(
		"opencode:" + sessionID,
	)
	require.NoError(t, err, "SyncSingleSession")

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"first part\nsecond part",
	)
}

func TestSyncAllOpenCodeStorageContentRewritePreservesArchive(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-content-rewrite"
	sessionPath := oc.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Content Rewrite",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, sessionID, "msg-u1", "user",
		1704067200000, nil,
	)
	partPath := oc.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"complete response", 1704067200000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	dbtest.WriteTestFile(t, partPath, []byte(
		`{"id":"part-u1","sessionID":"`+sessionID+`","messageID":"msg-u1","type":"text","text":"cut","time":{"created":1704067200000}}`,
	))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sessionPath, future, future), "touch session path")

	env.Engine.SyncAll(t.Context(), nil)

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"complete response",
	)
}

func TestSyncAllOpenCodeStorageMissingStepFinishPreservesTokens(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-missing-step-finish"
	sessionPath := oc.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Missing Step Finish",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, map[string]any{
			"modelID": "gpt-5.2-codex",
		},
	)
	oc.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"answer", 1704067201000,
	)
	stepFinishPath := oc.WriteJSON(t, filepath.Join(
		env.OpencodeDir, "storage", "part", "msg-a1", "part-a2.json",
	), map[string]any{
		"id":        "part-a2",
		"sessionID": sessionID,
		"messageID": "msg-a1",
		"type":      "step-finish",
		"tokens": map[string]any{
			"input":  300,
			"output": 200,
		},
		"time": map[string]any{
			"created": 1704067201001,
		},
	})

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	require.NoError(t, os.Remove(stepFinishPath), "remove step-finish part")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sessionPath, future, future), "touch session path")

	env.Engine.SyncAll(t.Context(), nil)

	full, err := env.DB.GetSessionFull(
		t.Context(), "opencode:"+sessionID,
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, full, "session missing after preserve")
	require.True(t, full.HasTotalOutputTokens, "session output tokens = (%v, %d), want (true, 200)", full.HasTotalOutputTokens, full.TotalOutputTokens)
	require.Equal(t, 200, full.TotalOutputTokens, "session output tokens = (%v, %d), want (true, 200)", full.HasTotalOutputTokens, full.TotalOutputTokens)
	require.True(t, full.HasPeakContextTokens, "session context tokens = (%v, %d), want (true, 300)", full.HasPeakContextTokens, full.PeakContextTokens)
	require.Equal(t, 300, full.PeakContextTokens, "session context tokens = (%v, %d), want (true, 300)", full.HasPeakContextTokens, full.PeakContextTokens)

	msgs := syncenv.FetchMessages(t, env.DB, "opencode:"+sessionID)
	require.Len(t, msgs, 1, "len(msgs) = %d, want 1", len(msgs))
	require.True(t, msgs[0].HasOutputTokens, "message output tokens = (%v, %d), want (true, 200)", msgs[0].HasOutputTokens, msgs[0].OutputTokens)
	require.Equal(t, 200, msgs[0].OutputTokens, "message output tokens = (%v, %d), want (true, 200)", msgs[0].HasOutputTokens, msgs[0].OutputTokens)
	require.True(t, msgs[0].HasContextTokens, "message context tokens = (%v, %d), want (true, 300)", msgs[0].HasContextTokens, msgs[0].ContextTokens)
	require.Equal(t, 300, msgs[0].ContextTokens, "message context tokens = (%v, %d), want (true, 300)", msgs[0].HasContextTokens, msgs[0].ContextTokens)
}

// TestSyncEngineOpenCodeToolCallReplace verifies that tool
// call data is fully replaced during OpenCode bulk sync, not
// left stale from a previous sync.
func TestSyncEngineOpenCodeToolCallReplace(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "proj-1", "/home/user/code/myapp")

	sessionID := "oc-tool-sess"
	var timeCreated int64 = 1704067200000
	var timeUpdated int64 = 1704067205000

	oc.AddSession(
		t, sessionID, "proj-1",
		timeCreated, timeUpdated,
	)

	// Assistant message with a tool call.
	oc.AddMessage(
		t, "msg-u1", sessionID, "user", timeCreated,
	)
	oc.AddMessage(
		t, "msg-a1", sessionID, "assistant",
		timeCreated+1,
	)
	oc.AddTextPart(
		t, "part-u1", sessionID, "msg-u1",
		"run ls", timeCreated,
	)
	oc.AddToolPart(
		t, "part-tool1", sessionID, "msg-a1",
		"bash", "call-1", timeCreated+1,
	)

	env.Engine.SyncAll(t.Context(), nil)

	agentviewID := "opencode:" + sessionID
	assertToolCallCount(t, env.DB, agentviewID, 1)

	// Replace: remove tool call, add text instead.
	oc.DeleteMessages(t, sessionID)
	oc.DeleteParts(t, sessionID)
	oc.AddMessage(
		t, "msg-u1-v2", sessionID, "user", timeCreated,
	)
	oc.AddMessage(
		t, "msg-a1-v2", sessionID, "assistant",
		timeCreated+1,
	)
	oc.AddTextPart(
		t, "part-u1-v2", sessionID, "msg-u1-v2",
		"run ls", timeCreated,
	)
	oc.AddTextPart(
		t, "part-a1-v2", sessionID, "msg-a1-v2",
		"here are the files", timeCreated+1,
	)
	oc.UpdateSessionTime(t, sessionID, timeUpdated+1000)

	env.Engine.SyncAll(t.Context(), nil)

	assertMessageContent(
		t, env.DB, agentviewID,
		"run ls", "here are the files",
	)
	assertToolCallCount(t, env.DB, agentviewID, 0)
}

// TestSyncEngineConcurrentSerialization verifies that
// SyncAll and ResyncAll are serialized by syncMu.
//
// Strategy: SyncAll's progress callback blocks on a
// barrier channel, holding the mutex. A second goroutine
// launches ResyncAll and signals when it enters its own
// progress callback. If the mutex works, the second
// signal only arrives after the barrier is released.
func TestSyncEngineConcurrentSerialization(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	for i := range 3 {
		content := testjsonl.NewSessionBuilder().
			AddClaudeUser(syncenv.TsZero, fmt.Sprintf("msg %d", i)).
			String()
		env.WriteClaudeSession(
			t, "proj",
			fmt.Sprintf("conc-%d.jsonl", i), content,
		)
	}

	// barrier blocks SyncAll's progress callback,
	// keeping syncMu held.
	barrier := make(chan struct{})
	// syncAllEntered signals that SyncAll is inside
	// the mutex-protected section.
	syncAllEntered := make(chan struct{})
	// resyncEntered signals that ResyncAll reached its
	// progress callback (i.e. acquired the mutex).
	resyncEntered := make(chan struct{})

	var syncOnce, resyncOnce gosync.Once

	syncProgress := func(_ sync.Progress) {
		syncOnce.Do(func() {
			close(syncAllEntered)
			<-barrier // hold mutex until released
		})
	}

	resyncProgress := func(_ sync.Progress) {
		resyncOnce.Do(func() {
			close(resyncEntered)
		})
	}

	var wg gosync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		env.Engine.SyncAll(t.Context(), syncProgress)
	}()

	// Wait until SyncAll is inside the locked section.
	<-syncAllEntered

	go func() {
		defer wg.Done()
		env.Engine.ResyncAll(t.Context(), resyncProgress)
	}()

	// ResyncAll should be blocked on the mutex. Give it
	// a moment to prove it can't enter.
	select {
	case <-resyncEntered:
		require.FailNow(t,
			"ResyncAll entered while SyncAll held mutex",
		)
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the held SyncAll mutex keeps ResyncAll out
		// Expected: ResyncAll is blocked.
	}

	// Release the barrier so SyncAll finishes.
	close(barrier)

	// Now ResyncAll should proceed.
	select {
	case <-resyncEntered:
		// Expected: ResyncAll acquired mutex.
	case <-time.After(5 * time.Second):
		require.FailNow(t, "ResyncAll never entered after barrier release")
	}

	wg.Wait()
}

// TestSyncEnginePostFilterCounts verifies that WriteBatch
// stores post-filter message counts (after pairAndFilter
// removes empty user+tool_result messages), not the raw
// parser counts.
func TestSyncEnginePostFilterCounts(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Build a session with 4 raw messages:
	//   1. user with content (kept)
	//   2. assistant with tool_use (kept)
	//   3. user with only tool_result, no text (filtered)
	//   4. assistant with text (kept)
	// Post-filter: 3 messages, 1 user message.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Read main.go").
		AddRaw(testjsonl.ClaudeAssistantJSON(
			[]map[string]any{{
				"type": "tool_use",
				"id":   "toolu_1",
				"name": "Read",
				"input": map[string]string{
					"file_path": "main.go",
				},
			}},
			syncenv.TsEarlyS1,
		)).
		AddRaw(testjsonl.ClaudeToolResultUserJSON(
			"toolu_1", "package main", syncenv.TsEarlyS5,
		)).
		AddClaudeAssistant(syncenv.TsEarlyS5, "Here it is.").
		String()

	env.WriteClaudeSession(
		t, "test-proj",
		"filter-count.jsonl", content,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1 + 0, Synced: 1, Skipped: 0})

	// Verify stored counts match post-filter values.
	syncenv.AssertSessionMessageCount(t, env.DB, "filter-count", 3)
	syncenv.AssertSessionState(t, env.DB, "filter-count", func(sess *db.Session) {
		assert.Equal(t, 1, sess.UserMessageCount, "user_message_count = %d, want 1", sess.UserMessageCount)
	})
}

// TestSyncSingleSessionPostFilterCounts verifies that
// writeSessionFull (used by SyncSingleSession) also stores
// post-filter counts.
func TestSyncSingleSessionPostFilterCounts(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content2 := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Read main.go").
		AddRaw(testjsonl.ClaudeAssistantJSON(
			[]map[string]any{{
				"type": "tool_use",
				"id":   "toolu_1",
				"name": "Read",
				"input": map[string]string{
					"file_path": "main.go",
				},
			}},
			syncenv.TsEarlyS1,
		)).
		AddRaw(testjsonl.ClaudeToolResultUserJSON(
			"toolu_1", "package main", syncenv.TsEarlyS5,
		)).
		AddClaudeAssistant(syncenv.TsEarlyS5, "Here it is.").
		String()

	env.WriteClaudeSession(
		t, "test-proj",
		"filter-single.jsonl", content2,
	)

	// SyncAll to populate the session in the DB.
	env.Engine.SyncAll(t.Context(), nil)

	// Corrupt stored counts and clear mtime so
	// SyncSingleSession re-parses via writeSessionFull.
	err := env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		res, err := tx.ExecContext(t.Context(),
			"UPDATE sessions"+
				" SET message_count = 999,"+
				" user_message_count = 999,"+
				" file_mtime = NULL"+
				" WHERE id = ?",
			"filter-single",
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n != 1 {
			return fmt.Errorf(
				"expected 1 row affected, got %d", n,
			)
		}
		return nil
	})
	require.NoError(t, err, "corrupt counts")

	err = env.Engine.SyncSingleSession(
		"filter-single",
	)
	require.NoError(t, err, "SyncSingleSession")

	// Counts should be corrected by writeSessionFull.
	syncenv.AssertSessionMessageCount(t, env.DB, "filter-single", 3)
	syncenv.AssertSessionState(t, env.DB, "filter-single", func(sess *db.Session) {
		assert.Equal(t, 1, sess.UserMessageCount, "user_message_count = %d, want 1", sess.UserMessageCount)
	})
}

func TestSyncEngineMultiClaudeDir(t *testing.T) {
	t.Parallel()
	claudeDir1 := t.TempDir()
	claudeDir2 := t.TempDir()
	env := syncenv.Setup(t, WithClaudeDirs([]string{claudeDir1, claudeDir2}))

	content1 := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Hello from dir1").
		String()
	content2 := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Hello from dir2").
		String()

	// Write sessions to different directories
	path1 := filepath.Join(claudeDir1, "proj1", "sess1.jsonl")
	dbtest.WriteTestFile(t, path1, []byte(content1))

	path2 := filepath.Join(claudeDir2, "proj2", "sess2.jsonl")
	dbtest.WriteTestFile(t, path2, []byte(content2))

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 2, Synced: 2, Skipped: 0})

	syncenv.AssertSessionMessageCount(t, env.DB, "sess1", 1)
	syncenv.AssertSessionMessageCount(t, env.DB, "sess2", 1)

	// SyncPaths should work across directories
	appended := content1 + testjsonl.NewSessionBuilder().
		AddClaudeAssistant(syncenv.TsEarlyS5, "Reply").
		String()
	os.WriteFile(path1, []byte(appended), 0o644)
	env.Engine.SyncPaths([]string{path1})

	syncenv.AssertSessionMessageCount(t, env.DB, "sess1", 2)

	// FindSourceFile should search across directories
	src := env.Engine.FindSourceFile(t.Context(), "sess2")
	assert.NotEmpty(t, src, "FindSourceFile failed for sess2 in second directory")
}

// TestSyncEngineMultiCursorDir verifies that SyncAll and
// SyncPaths work when multiple Cursor project directories
// are configured, and that the containment check in
// processCursor correctly identifies the containing root
// for files under non-first directories.
func TestSyncEngineMultiCursorDir(t *testing.T) {
	t.Parallel()
	cursorDir1 := t.TempDir()
	cursorDir2 := t.TempDir()
	env := syncenv.Setup(
		t, WithCursorDirs([]string{cursorDir1, cursorDir2}),
	)

	transcript1 := "user:\nHello from cursor dir1\n" +
		"assistant:\nHi from dir1!\n"
	transcript2 := "user:\nHello from cursor dir2\n" +
		"assistant:\nHi from dir2!\n"

	// Write sessions to different Cursor directories.
	// Cursor project dir uses hyphenated encoding.
	env.WriteCursorSession(
		t, cursorDir1,
		"Users-alice-code-proj1",
		"sess1.txt", transcript1,
	)
	path2 := env.WriteCursorSession(
		t, cursorDir2,
		"Users-alice-code-proj2",
		"sess2.txt", transcript2,
	)

	// SyncAll should discover sessions from both dirs.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2, Synced: 2, Skipped: 0,
	})

	syncenv.AssertSessionState(
		t, env.DB, "cursor:sess1",
		func(sess *db.Session) {
			assert.Equal(t, "cursor", sess.Agent, "agent = %q, want cursor", sess.Agent)
		},
	)
	syncenv.AssertSessionState(
		t, env.DB, "cursor:sess2",
		func(sess *db.Session) {
			assert.Equal(t, "cursor", sess.Agent, "agent = %q, want cursor", sess.Agent)
		},
	)

	// SyncPaths should handle a file from the second dir.
	updated := "user:\nHello from cursor dir2\n" +
		"assistant:\nHi from dir2!\n" +
		"user:\nFollow-up\n" +
		"assistant:\nGot it.\n"
	os.WriteFile(path2, []byte(updated), 0o644)
	env.Engine.SyncPaths([]string{path2})

	syncenv.AssertSessionMessageCount(t, env.DB, "cursor:sess2", 4)

	// FindSourceFile should work across directories.
	src := env.Engine.FindSourceFile(t.Context(), "cursor:sess2")
	assert.NotEmpty(t, src, "FindSourceFile failed for cursor:sess2 "+"in second directory")
}

func TestSyncPathsCursorNestedLayout(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	path := env.WriteNestedCursorSession(
		t, env.CursorDir,
		"Users-alice-code-nested-proj",
		"nested-sync", ".jsonl",
		"user:\nHello nested cursor\nassistant:\nHi there!\n",
	)

	env.Engine.SyncPaths([]string{path})

	assertSessionProject(
		t, env.DB, "cursor:nested-sync", "nested_proj",
	)
	syncenv.AssertSessionMessageCount(
		t, env.DB, "cursor:nested-sync", 2,
	)
}

func TestSyncCursorSubagentTranscriptLinksParentSession(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	project := "Users-alice-code-nested-proj"
	env.WriteNestedCursorSession(
		t, env.CursorDir, project, "parent-sync", ".jsonl",
		`{"role":"user","message":{"content":"<user_query>Delegate</user_query>"}}`+"\n"+
			`{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Subagent","id":null,"input":{"subagent_type":"explore","prompt":"Look around"}}]}}`+"\n",
	)
	env.WriteSession(
		t, env.CursorDir,
		filepath.Join(project, "agent-transcripts", "parent-sync", "subagents", "child-sync.jsonl"),
		`{"role":"user","message":{"content":"<user_query>Look around</user_query>"}}`+"\n"+
			`{"role":"assistant","message":{"content":"Found it."}}`+"\n",
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2, Synced: 2, Skipped: 0,
	})

	child, err := env.DB.GetSession(t.Context(), "cursor:child-sync")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "cursor:parent-sync", *child.ParentSessionID)
	assert.Equal(t, "subagent", child.RelationshipType)
	assertSessionProject(t, env.DB, "cursor:child-sync", "nested_proj")
	syncenv.AssertSessionMessageCount(t, env.DB, "cursor:child-sync", 2)

	parent, err := env.DB.GetSession(t.Context(), "cursor:parent-sync")
	require.NoError(t, err)
	assert.Nil(t, parent.ParentSessionID)

	// A child written after the parent was synced arrives through the
	// watcher's changed-path route rather than a full discovery pass.
	later := env.WriteSession(
		t, env.CursorDir,
		filepath.Join(project, "agent-transcripts", "parent-sync", "subagents", "later-sync.jsonl"),
		`{"role":"user","message":{"content":"<user_query>Verify</user_query>"}}`+"\n"+
			`{"role":"assistant","message":{"content":"Verified."}}`+"\n",
	)
	env.Engine.SyncPaths([]string{later})

	laterSess, err := env.DB.GetSession(t.Context(), "cursor:later-sync")
	require.NoError(t, err)
	require.NotNil(t, laterSess.ParentSessionID)
	assert.Equal(t, "cursor:parent-sync", *laterSess.ParentSessionID)
	assert.Equal(t, "subagent", laterSess.RelationshipType)
	assertSessionProject(t, env.DB, "cursor:later-sync", "nested_proj")
}

func TestSyncPathsCursorDuplicateSubagentPreservesCanonicalSession(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	transcripts := filepath.Join("project-a", "agent-transcripts")
	canonical := env.WriteSession(t, env.CursorDir,
		filepath.Join(transcripts, "aaa", "subagents", "child.jsonl"),
		`{"role":"user","message":{"content":"Canonical child content"}}`+"\n",
	)
	duplicate := env.WriteSession(t, env.CursorDir,
		filepath.Join(transcripts, "bbb", "subagents", "child.jsonl"),
		`{"role":"user","message":{"content":"Different duplicate content"}}`+"\n"+
			`{"role":"assistant","message":{"content":"Duplicate response"}}`+"\n",
	)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1})
	assert.Equal(t, canonical, env.DB.GetSessionFilePath(t.Context(), "cursor:child"))

	env.Engine.SyncPaths([]string{duplicate})

	assert.Equal(t, canonical, env.DB.GetSessionFilePath(t.Context(), "cursor:child"))
	assertMessageContent(t, env.DB, "cursor:child", "Canonical child content")
	child, err := env.DB.GetSession(t.Context(), "cursor:child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "cursor:aaa", *child.ParentSessionID)
}

func TestSyncCursorSubagentWithMissingParentTranscript(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	env.WriteSession(
		t, env.CursorDir,
		filepath.Join(
			"Users-alice-code-nested-proj", "agent-transcripts",
			"gone-parent", "subagents", "orphan-child.jsonl",
		),
		`{"role":"user","message":{"content":"<user_query>Look around</user_query>"}}`+"\n"+
			`{"role":"assistant","message":{"content":"Found it."}}`+"\n",
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1, Skipped: 0,
	})

	child, err := env.DB.GetSession(t.Context(), "cursor:orphan-child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "cursor:gone-parent", *child.ParentSessionID)
	assert.Equal(t, "subagent", child.RelationshipType)

	// The sidebar promotes a child whose parent row is absent to a root, so
	// the session stays reachable instead of hanging off a missing parent.
	index, err := env.DB.GetSidebarSessionIndex(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	ids := make([]string, 0, len(index.Sessions))
	for _, row := range index.Sessions {
		ids = append(ids, row.ID)
	}
	assert.Contains(t, ids, "cursor:orphan-child")
}

func TestSyncSingleSessionCursorNestedLayoutPreservesProject(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	path := env.WriteNestedCursorSession(
		t, env.CursorDir,
		"Users-alice-code-nested-proj",
		"nested-resync", ".jsonl",
		"user:\nHello nested cursor\nassistant:\nHi there!\n",
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1, Skipped: 0,
	})
	assertSessionProject(
		t, env.DB, "cursor:nested-resync", "nested_proj",
	)

	updated := "user:\nHello nested cursor\n" +
		"assistant:\nHi there!\n" +
		"user:\nFollow-up\n" +
		"assistant:\nGot it.\n"
	require.NoError(t, os.WriteFile(path, []byte(updated), 0o644), "WriteFile")

	err := env.Engine.SyncSingleSession(
		"cursor:nested-resync",
	)
	require.NoError(t, err, "SyncSingleSession")

	assertSessionProject(
		t, env.DB, "cursor:nested-resync", "nested_proj",
	)
	syncenv.AssertSessionMessageCount(
		t, env.DB, "cursor:nested-resync", 4,
	)
}

func TestSyncForkDetection(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Main branch: a->b->c->d->e->f->g->h->k->l (5 user turns)
	// Fork from b: i->j (1 user turn on fork branch)
	// First branch from b has 4 user turns (c,e,g,k) > 3 = large gap
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "ok", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "step2", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "ok2", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:00:04Z", "step3", "e", "d").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:05Z", "ok3", "f", "e").
		AddClaudeUserWithUUID("2024-01-01T10:00:06Z", "step4", "g", "f").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:07Z", "ok4", "h", "g").
		AddClaudeUserWithUUID("2024-01-01T10:00:08Z", "step5", "k", "h").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:09Z", "ok5", "l", "k").
		AddClaudeUserWithUUID("2024-01-01T10:01:00Z", "fork-start", "i", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:01Z", "fork-ok", "j", "i").
		String()

	env.WriteClaudeSession(t, "test-proj", "parent-uuid.jsonl", content)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 2, Skipped: 0})

	syncenv.AssertSessionMessageCount(t, env.DB, "parent-uuid", 10)
	syncenv.AssertSessionMessageCount(t, env.DB, "parent-uuid-i", 2)

	syncenv.AssertSessionState(t, env.DB, "parent-uuid-i", func(sess *db.Session) {
		require.NotNil(t, sess.ParentSessionID, "fork parent = nil, want parent-uuid")
		assert.Equal(t, "parent-uuid", *sess.ParentSessionID, "fork parent = %v, want parent-uuid", sess.ParentSessionID)
		assert.Equal(t, "fork", sess.RelationshipType, "fork relationship_type = %q, want fork", sess.RelationshipType)
	})
}

func TestSyncSmallGapRetry(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Main: a->b->c->d (1 user turn after fork point = small gap)
	// Retry from b: e->f
	content := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "ok", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "try1", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "resp1", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:01:00Z", "try2", "e", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:01Z", "resp2", "f", "e").
		String()

	env.WriteClaudeSession(t, "test-proj", "retry-uuid.jsonl", content)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{TotalSessions: 1, Synced: 1, Skipped: 0})

	syncenv.AssertSessionMessageCount(t, env.DB, "retry-uuid", 4)
}

func TestResyncAllReplacesMessageContent(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	sessionID := "gem-resync-test"
	hash := "resync123"

	content := testjsonl.GeminiSessionJSON(
		sessionID, hash, syncenv.TsEarly, syncenv.TsEarlyS5,
		[]map[string]any{
			testjsonl.GeminiUserMsg(
				"u1", syncenv.TsEarly, "Explain this code",
			),
			testjsonl.GeminiAssistantMsg(
				"a1", syncenv.TsEarlyS5, "Here is the explanation.",
				&testjsonl.GeminiMsgOpts{
					Thoughts: []testjsonl.GeminiThought{{
						Subject:     "Analysis",
						Description: "Reading the code",
						Timestamp:   syncenv.TsEarlyS1,
					}},
				},
			),
		},
	)

	relPath := filepath.Join(
		"tmp", hash, "chats", "session-001.json",
	)
	env.WriteGeminiSession(t, relPath, content)

	// Initial sync.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1,
	})

	fullID := "gemini:" + sessionID
	msgs := syncenv.FetchMessages(t, env.DB, fullID)
	require.Len(t, msgs, 2, "got %d messages, want 2", len(msgs))

	// Simulate a parser change by directly modifying message
	// content in the DB. This mirrors what happens when the Go
	// parser is updated (e.g. thinking format change) but the
	// source files on disk are unchanged.
	err := env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE messages SET content = ?"+
				" WHERE session_id = ? AND ordinal = 1",
			"stale content from old parser",
			fullID,
		)
		return err
	})
	require.NoError(t, err, "update message content")

	// Capture FTS state before resync so a regression that
	// breaks FTS isn't masked by HasFTS() returning false
	// post-resync.
	hadFTS := env.DB.HasFTS(t.Context())

	// ResyncAll should re-parse and replace message content. Gemini is
	// provider-authoritative, so it has no DB-backed mtime skip; a plain
	// SyncAll would also re-parse the unchanged file. ResyncAll additionally
	// drops and rebuilds the FTS index, which is what this test guards.
	env.Engine.ResyncAll(t.Context(), nil)
	msgs = syncenv.FetchMessages(t, env.DB, fullID)
	require.Len(t, msgs, 2, "got %d messages after resync, want 2", len(msgs))
	assert.NotContains(t, msgs[1].Content, "stale content", "ResyncAll did not replace message content")
	assert.Contains(t, msgs[1].Content, "Here is the explanation.",
		"unexpected content after resync: %q", msgs[1].Content)

	// FTS search should work after resync (index was dropped
	// and rebuilt).
	if hadFTS {
		require.True(t, env.DB.HasFTS(t.Context()), "FTS available before resync but not after")
		page, err := env.DB.Search(
			t.Context(),
			db.SearchFilter{Query: "explanation"},
		)
		require.NoError(t, err, "search after resync")
		assert.NotEmpty(t, page.Results, "FTS search returned no results after resync")
	}
}

func TestResyncAllPreservesTrashedSessionData(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	original := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "original trashed prompt").
		AddClaudeAssistant(tsZeroS5, "original trashed reply").
		String()
	path := env.WriteClaudeSession(
		t, "test-proj", "resync-trash.jsonl", original,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1,
	})
	orphanContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "orphan prompt").
		AddClaudeAssistant(tsZeroS5, "orphan reply").
		String()
	orphanPath := env.WriteClaudeSession(
		t, "test-proj", "active-orphan.jsonl", orphanContent,
	)
	env.Engine.SyncPaths([]string{orphanPath})
	syncenv.AssertSessionMessageCount(t, env.DB, "active-orphan", 2)
	require.NoError(t, env.DB.UpdateSessionSignals(t.Context(),
		"active-orphan",
		db.SessionSignalUpdate{
			Outcome:           "completed",
			OutcomeConfidence: "high",
			EndedWithRole:     "assistant",
			HealthScore:       new(94),
			HealthGrade:       new("A"),
			QualitySignals: db.QualitySignals{
				Version:                     db.CurrentQualitySignalVersion,
				ShortPromptCount:            1,
				MissingSuccessCriteriaCount: 1,
			},
		},
	), "UpdateSessionSignals orphan")
	require.NoError(t, os.Remove(orphanPath), "remove orphan source")

	require.NoError(t, env.DB.SoftDeleteSession(t.Context(), "resync-trash"), "SoftDeleteSession")

	replacement := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "replacement prompt").
		AddClaudeAssistant(tsZeroS5, "replacement reply").
		String()
	dbtest.WriteTestFile(t, path, []byte(replacement))

	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "ResyncAll aborted: %+v", stats)
	syncenv.AssertSessionMessageCount(t, env.DB, "active-orphan", 2)
	syncenv.AssertSessionState(t, env.DB, "active-orphan", func(sess *db.Session) {
		if sess.HealthScore == nil || *sess.HealthScore != 94 {
			require.FailNowf(t, "test failed", "orphan health score = %v, want 94", sess.HealthScore)
		}
		qs := sess.StoredQualitySignals()
		if qs == nil {
			require.FailNow(t, "orphan quality signals were not preserved")
		}
		if qs.Version != db.CurrentQualitySignalVersion ||
			qs.ShortPromptCount != 1 ||
			qs.MissingSuccessCriteriaCount != 1 {
			require.FailNowf(t, "test failed", "orphan quality signals = %+v, want preserved prompt signals", qs)
		}
	})

	full, err := env.DB.GetSessionFull(
		t.Context(), "resync-trash",
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, full, "trashed session was not preserved as trashed")
	require.NotNil(t, full.DeletedAt, "trashed session was not preserved as trashed")
	msgs := syncenv.FetchMessages(t, env.DB, "resync-trash")
	require.Len(t, msgs, 2, "messages = %d, want 2", len(msgs))
	require.Equal(t, "original trashed prompt", msgs[0].Content, "trashed content = %q, want original content", msgs[0].Content)
}

// TestResyncAllSurfacesQueuedCommands locks in that bumping
// dataVersion (which forces a full resync) recovers Claude
// queued_command attachments dropped by older parser versions.
// Old DBs synced before the parser fix have no row for the
// mid-flight user message; ResyncAll must replay the file and
// reinstate it.
func TestResyncAllSurfacesQueuedCommands(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsEarly),
		testjsonl.ClaudeAssistantJSON([]map[string]any{
			{"type": "text", "text": "starting"},
		}, syncenv.TsEarlyS1),
		testjsonl.ClaudeQueuedCommandJSON(
			"also do X", "2024-01-01T10:00:02Z",
		),
		testjsonl.ClaudeAssistantJSON([]map[string]any{
			{"type": "text", "text": "done"},
		}, syncenv.TsEarlyS5),
	)

	env.WriteClaudeSession(
		t, "test-proj", "queued-resync.jsonl", content,
	)

	// Initial sync uses the current parser, which surfaces the
	// queued_command as message ordinal 2.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1,
	})

	const sessionID = "queued-resync"
	msgs := syncenv.FetchMessages(t, env.DB, sessionID)
	require.Len(t, msgs, 4, "initial sync: got %d messages, want 4", len(msgs))

	// Simulate an old-parser DB by removing the queued_command
	// row directly. Older versions of the parser would never
	// have stored it.
	err := env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"DELETE FROM messages WHERE session_id = ?"+
				" AND source_subtype = 'queued_command'",
			sessionID,
		)
		return err
	})
	require.NoError(t, err, "delete queued_command row")
	msgs = syncenv.FetchMessages(t, env.DB, sessionID)
	require.Len(t, msgs, 3, "after stale simulation: got %d, want 3", len(msgs))

	// SyncAll must NOT recover the dropped row: the source
	// file is unchanged on disk, so the engine skips it.
	stats := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Skipped, "SyncAll: expected Skipped=1, got %d", stats.Skipped)
	msgs = syncenv.FetchMessages(t, env.DB, sessionID)
	require.Len(t, msgs, 3, "after SyncAll: got %d, want 3", len(msgs))

	// ResyncAll re-parses every session from scratch and the
	// queued_command reappears.
	env.Engine.ResyncAll(t.Context(), nil)

	msgs = syncenv.FetchMessages(t, env.DB, sessionID)
	require.Len(t, msgs, 4, "after ResyncAll: got %d, want 4", len(msgs))

	var queued *db.Message
	for i := range msgs {
		if msgs[i].SourceSubtype == "queued_command" {
			queued = &msgs[i]
			break
		}
	}
	require.NotNil(t, queued, "ResyncAll did not restore queued_command row")
	assert.Equal(t, "also do X", queued.Content, "queued_command content = %q, want %q", queued.Content, "also do X")
	assert.Equal(t, "user", queued.Role, "queued_command role = %q, want user", queued.Role)
	assert.False(t, queued.IsSystem, "queued_command should not be is_system=true")
}

func TestResyncAllPreservesInsights(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Hello").
		AddClaudeAssistant(syncenv.TsEarlyS5, "Hi there!").
		String()

	env.WriteClaudeSession(
		t, "test-proj", "insight-test.jsonl", content,
	)

	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "insight-test", 2)

	// Insert two insights and delete the first so the surviving
	// row has an ID gap that ResyncAll must preserve.
	deletedID, err := env.DB.InsertInsight(t.Context(), annotationdb.Insight{
		Type:     "daily_activity",
		DateFrom: "2025-01-14",
		DateTo:   "2025-01-14",
		Agent:    "claude",
		Content:  "deleted before resync",
	})
	require.NoError(t, err, "InsertInsight deleted")
	keptID, err := env.DB.InsertInsight(t.Context(), annotationdb.Insight{
		Type:     "daily_activity",
		DateFrom: "2025-01-15",
		DateTo:   "2025-01-15",
		Agent:    "claude",
		Content:  "test insight survives resync",
	})
	require.NoError(t, err, "InsertInsight kept")
	require.NoError(t, env.DB.DeleteInsight(t.Context(), deletedID), "DeleteInsight")

	// ResyncAll should rebuild sessions and preserve
	// insights and their IDs.
	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.NotZero(t, stats.Synced, "expected at least 1 synced session")

	syncenv.AssertSessionMessageCount(t, env.DB, "insight-test", 2)

	insights, err := env.DB.ListInsights(
		t.Context(), annotationdb.InsightFilter{},
	)
	require.NoError(t, err, "ListInsights")
	require.Len(t, insights, 1, "got %d insights, want 1", len(insights))
	assert.Equal(t, keptID, insights[0].ID, "insight ID = %d, want preserved %d", insights[0].ID, keptID)
	assert.Equal(t, "test insight survives resync", insights[0].Content, "insight content = %q, want preserved", insights[0].Content)
}

func TestResyncAllConsumesCopiedHierarchyRepairs(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hierarchy repair session").
		AddClaudeAssistant(syncenv.TsEarlyS5, "hierarchy repair reply").
		String()
	env.WriteClaudeSession(t, "test-proj", "hierarchy-repair.jsonl", content)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1,
	})
	require.NoError(t, env.DB.QueueSubagentParentRepairs(t.Context(),
		[]string{"queued-relink"},
	))
	require.NoError(t, env.DB.QueueSubagentParentCleanupRepairs(t.Context(),
		[]string{"queued-cleanup"},
	))

	var repairCounts [][2]int
	stats := env.Engine.ResyncAll(t.Context(), func(p sync.Progress) {
		if p.Phase == sync.PhaseFinalizing && p.SessionsTotal > 0 {
			assert.True(t, p.Resync)
			repairCounts = append(repairCounts, [2]int{p.SessionsDone, p.SessionsTotal})
		}
	})

	require.False(t, stats.Aborted, "resync aborted: %v", stats.Warnings)
	assert.Equal(t, [][2]int{{0, 2}, {2, 2}}, repairCounts)
	for _, table := range []string{
		"subagent_parent_repair_queue",
		"subagent_parent_cleanup_queue",
	} {
		var pending int
		require.NoError(t, env.DB.Reader().QueryRow(t.Context(),
			"SELECT count(*) FROM "+table,
		).Scan(&pending))
		assert.Zero(t, pending, "%s must be consumed before swap", table)
	}
}

func TestResyncAllAbortsWhenCopiedHierarchyRepairFails(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "original hierarchy repair session").
		AddClaudeAssistant(syncenv.TsEarlyS5, "original hierarchy repair reply").
		String()
	env.WriteClaudeSession(
		t, "test-proj", "hierarchy-repair-resync.jsonl", content,
	)
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1,
	})
	require.NoError(t, env.DB.QueueSubagentParentRepairs(t.Context(),
		[]string{"queued-hierarchy-repair"},
	))

	stats, err := env.Engine.ResyncAllWithOptions(
		t.Context(), nil,
		sync.RebuildOptions{Contributors: []sync.RebuildContributor{{
			Name: "repair-failure-fixture",
			Config: sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentClaude: {t.TempDir()},
				},
				Machine:   "repair-fixture",
				IDPrefix:  "repair-fixture~",
				Ephemeral: true,
			},
			AfterSync: func(_ *sync.Engine, tempDB *archivedb.DB) error {
				return tempDB.Update(t.Context(), func(tx *sql.Tx) error {
					_, triggerErr := tx.ExecContext(t.Context(), `
						CREATE TRIGGER fail_copied_hierarchy_repair
						BEFORE DELETE ON subagent_parent_repair_queue
						BEGIN
							SELECT RAISE(FAIL, 'injected copied hierarchy repair failure');
						END`)
					return triggerErr
				})
			},
		}}},
	)

	require.ErrorContains(t, err, "injected copied hierarchy repair failure")
	assert.True(t, stats.Aborted)
	assert.Contains(t, strings.Join(stats.Warnings, "\n"),
		"hierarchy repair failed, aborting swap")
	syncenv.AssertSessionMessageCount(t, env.DB, "hierarchy-repair-resync", 2)
	assert.NoFileExists(t, env.DB.Path()+"-resync")
}

func TestResyncAllPreservesModelPricing(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Hello").
		AddClaudeAssistant(syncenv.TsEarlyS5, "Hi there!").
		String()

	env.WriteClaudeSession(
		t, "test-proj", "pricing-test.jsonl", content,
	)

	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "pricing-test", 2)

	require.NoError(t, env.DB.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:  "claude-opus-4-8",
			InputPerMTok:  money.MustParseDollars("15"),
			OutputPerMTok: money.MustParseDollars("75"),
		},
	}), "UpsertModelPricing")

	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.NotZero(t, stats.Synced, "expected at least 1 synced session")

	pricing, err := env.DB.GetModelPricing("claude-opus-4-8")
	require.NoError(t, err, "GetModelPricing")
	require.NotNil(t, pricing,
		"model pricing must survive the resync swap")
	assert.Equal(t, money.MustParseDollars("15"), pricing.InputPerMTok, "input rate")
	assert.Equal(t, money.MustParseDollars("75"), pricing.OutputPerMTok, "output rate")
}

func TestResyncAllAbortsWhenSessionSnapshotMetadataCannotCopy(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "original content").
		AddClaudeAssistant(syncenv.TsEarlyS5, "original reply").
		String()
	env.WriteClaudeSession(t, "test-proj", "metadata-copy.jsonl", content)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "metadata-copy", 2)

	dbPath := env.DB.Path()
	require.NoError(t, env.DB.Close())
	raw, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), `DROP TABLE starred_sessions;
		CREATE TABLE starred_sessions (broken_column TEXT)`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	require.NoError(t, env.DB.Reopen())

	stats := env.Engine.ResyncAll(t.Context(), nil)

	assert.True(t, stats.Aborted)
	assert.Contains(t, strings.Join(stats.Warnings, "\n"),
		"session metadata copy failed, aborting swap")
	syncenv.AssertSessionMessageCount(t, env.DB, "metadata-copy", 2)
}

// TestResyncAllAbortsOnFailures verifies that ResyncAll
// does not swap the DB when sync has more failures than
// successes.
func TestResyncAllAbortsOnFailures(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "original content").
		AddClaudeAssistant(syncenv.TsEarlyS5, "original reply").
		String()

	env.WriteClaudeSession(
		t, "test-proj", "abort-test.jsonl", content,
	)

	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "abort-test", 2)

	if runtime.GOOS == "windows" {
		t.Skip("chmod(0) does not prevent reads on Windows")
	}
	if os.Getuid() == 0 {
		t.Skip("root can read mode-0 files")
	}

	// Make the file unreadable so the parser returns a hard
	// error. This is deterministic: os.Open will fail with
	// a permission error on every attempt.
	sessionPath := filepath.Join(
		env.ClaudeDir, "test-proj", "abort-test.jsonl",
	)
	require.NoError(t, os.Chmod(sessionPath, 0), "chmod")
	t.Cleanup(func() {
		os.Chmod(sessionPath, 0o644)
	})

	stats := env.Engine.ResyncAll(t.Context(), nil)

	require.NotEqual(t, 0, stats.Failed, "expected failures, got 0")
	require.NotZero(t, stats.TotalSessions, "expected TotalSessions > 0")

	assert.True(t, stats.Aborted, "expected Aborted = true")

	hasAbortWarning := false
	for _, w := range stats.Warnings {
		if strings.Contains(w, "resync aborted") {
			hasAbortWarning = true
		}
	}
	assert.True(t, hasAbortWarning, "expected 'resync aborted' warning")

	// Original data should be preserved since swap was
	// aborted.
	syncenv.AssertSessionMessageCount(t, env.DB, "abort-test", 2)
	assertMessageContent(
		t, env.DB, "abort-test",
		"original content", "original reply",
	)
}

// TestResyncAllAbortsWithForkAndFailures exercises the abort
// guard's file-level counting. A fork-producing file yields
// Synced=2 from filesOK=1. Two unreadable files add Failed=2.
// The abort guard should fire because Failed(2) > filesOK(1),
// even though Failed(2) == Synced(2) would pass a naive
// session-level comparison.
func TestResyncAllAbortsWithForkAndFailures(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("chmod(0) does not prevent reads on Windows")
	}
	if os.Getuid() == 0 {
		t.Skip("root can read mode-0 files")
	}

	env := syncenv.Setup(t)

	// File 1: fork-producing session (1 file → 2 sessions).
	// Main branch has 5 user turns; fork from b creates a
	// 4-turn gap (>3) which triggers fork detection.
	forkContent := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID(
			"2024-01-01T10:00:00Z", "start", "a", "",
		).
		AddClaudeAssistantWithUUID(
			"2024-01-01T10:00:01Z", "ok", "b", "a",
		).
		AddClaudeUserWithUUID(
			"2024-01-01T10:00:02Z", "s2", "c", "b",
		).
		AddClaudeAssistantWithUUID(
			"2024-01-01T10:00:03Z", "ok2", "d", "c",
		).
		AddClaudeUserWithUUID(
			"2024-01-01T10:00:04Z", "s3", "e", "d",
		).
		AddClaudeAssistantWithUUID(
			"2024-01-01T10:00:05Z", "ok3", "f", "e",
		).
		AddClaudeUserWithUUID(
			"2024-01-01T10:00:06Z", "s4", "g", "f",
		).
		AddClaudeAssistantWithUUID(
			"2024-01-01T10:00:07Z", "ok4", "h", "g",
		).
		AddClaudeUserWithUUID(
			"2024-01-01T10:00:08Z", "s5", "k", "h",
		).
		AddClaudeAssistantWithUUID(
			"2024-01-01T10:00:09Z", "ok5", "l", "k",
		).
		AddClaudeUserWithUUID(
			"2024-01-01T10:01:00Z", "fork", "i", "b",
		).
		AddClaudeAssistantWithUUID(
			"2024-01-01T10:01:01Z", "fork-ok", "j", "i",
		).
		String()

	env.WriteClaudeSession(
		t, "proj", "forked.jsonl", forkContent,
	)

	// Files 2 & 3: normal sessions that we'll make unreadable.
	for _, name := range []string{"bad1.jsonl", "bad2.jsonl"} {
		c := testjsonl.NewSessionBuilder().
			AddClaudeUser(syncenv.TsEarly, "hello").
			String()
		env.WriteClaudeSession(t, "proj", name, c)
	}

	// Initial sync: all 3 files parse fine.
	// Fork file produces 2 sessions: "forked" (10 msgs)
	// and "forked-i" (2 msgs).
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "forked", 10)
	syncenv.AssertSessionMessageCount(t, env.DB, "forked-i", 2)

	// Make both normal files unreadable.
	for _, name := range []string{"bad1.jsonl", "bad2.jsonl"} {
		p := filepath.Join(env.ClaudeDir, "proj", name)
		require.NoError(t, os.Chmod(p, 0), "chmod %s", name)
		t.Cleanup(func() { os.Chmod(p, 0o644) })
	}

	stats := env.Engine.ResyncAll(t.Context(), nil)

	// Expect: filesOK=1, Failed=2, Synced=2.
	// Abort should fire because Failed(2) > filesOK(1).
	require.Equal(t, 2, stats.Failed, "Failed = %d, want 2", stats.Failed)
	require.Equal(t, 2, stats.Synced, "Synced = %d, want 2", stats.Synced)

	hasAbortWarning := false
	for _, w := range stats.Warnings {
		if strings.Contains(w, "resync aborted") {
			hasAbortWarning = true
		}
	}
	assert.True(t, hasAbortWarning, "expected abort: Failed(2) > filesOK(1) "+"should trigger even though Failed == Synced")

	// Original data preserved.
	syncenv.AssertSessionMessageCount(t, env.DB, "forked", 10)
	syncenv.AssertSessionMessageCount(t, env.DB, "forked-i", 2)
}

// TestResyncAllPostReopenAvailability verifies that reads and
// writes work through the DB handle after ResyncAll completes
// the close-rename-reopen cycle.
func TestResyncAllPostReopenAvailability(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "availability check").
		AddClaudeAssistant(syncenv.TsEarlyS5, "still here").
		String()

	env.WriteClaudeSession(
		t, "avail-proj", "avail.jsonl", content,
	)

	// Initial sync.
	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1,
	})

	// Resync triggers the full close-rename-reopen cycle.
	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced, "resync: synced = %d, want 1", stats.Synced)
	assert.False(t, stats.Aborted, "unexpected Aborted = true on successful resync")
	for _, w := range stats.Warnings {
		assert.Fail(t, "unexpected warning", w)
	}

	// Verify reads work on the reopened DB.
	s, err := env.DB.GetSession(
		t.Context(), "avail",
	)
	require.NoError(t, err, "GetSession after resync")
	require.NotNil(t, s, "session missing after resync")

	msgs := syncenv.FetchMessages(t, env.DB, "avail")
	require.Len(t, msgs, 2, "got %d messages, want 2", len(msgs))

	// Verify writes work on the reopened DB.
	err = env.DB.UpsertSession(t.Context(), db.Session{
		ID:           "post-resync-write",
		Project:      "avail-proj",
		Machine:      "local",
		Agent:        "claude",
		MessageCount: 1,
	})
	require.NoError(t, err, "UpsertSession after resync")
	s2, err := env.DB.GetSession(
		t.Context(), "post-resync-write",
	)
	require.NoError(t, err, "GetSession post-write")
	require.NotNil(t, s2, "session written after resync not found")

	// Verify a subsequent SyncAll still works (engine state
	// is consistent with the reopened DB).
	stats2 := env.Engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 0, stats2.Synced, "post-resync SyncAll: synced=%d skipped=%d", stats2.Synced, stats2.Skipped)
	assert.Equal(t, 1, stats2.Skipped, "post-resync SyncAll: synced=%d skipped=%d", stats2.Synced, stats2.Skipped)
}

// TestResyncAllConcurrentReads verifies that concurrent reads
// through the DB handle don't panic or deadlock while ResyncAll
// runs the close-rename-reopen cycle.
func TestResyncAllConcurrentReads(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "concurrent engine").
		AddClaudeAssistant(syncenv.TsEarlyS5, "response").
		String()

	env.WriteClaudeSession(
		t, "conc-proj", "conc.jsonl", content,
	)

	env.Engine.SyncAll(t.Context(), nil)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var wg gosync.WaitGroup

	// Start readers before resync.
	readersReady := make(chan struct{})
	var readyCount gosync.WaitGroup
	readyCount.Add(4)

	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				s, _ := env.DB.GetSession(ctx, "conc")
				// Signal ready after first successful read.
				if s != nil {
					readyCount.Done()
					break
				}
			}
			for {
				select {
				case <-ctx.Done():
					return
				default:
				}
				// Ignore errors; the test verifies no
				// panics/deadlocks and post-resync health.
				env.DB.GetSession(ctx, "conc")
			}
		})
	}

	// Wait for all readers to complete one successful read.
	go func() {
		readyCount.Wait()
		close(readersReady)
	}()
	<-readersReady

	// Run resync while readers are active.
	stats := env.Engine.ResyncAll(t.Context(), nil)
	cancel()
	wg.Wait()

	require.Equal(t, 1, stats.Synced, "resync: synced = %d, want 1", stats.Synced)

	// Post-resync reads must succeed.
	s, err := env.DB.GetSession(
		t.Context(), "conc",
	)
	require.NoError(t, err, "GetSession after resync")
	require.NotNil(t, s, "session missing after resync")
}

// TestResyncAllAbortsOnEmptyDiscovery verifies that resync does
// not replace a populated DB with an empty one when discovery
// returns zero files (e.g. session directories are temporarily
// inaccessible or misconfigured).
func TestResyncAllAbortsOnEmptyDiscovery(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	// Seed existing data via initial sync.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "keep me").
		AddClaudeAssistant(syncenv.TsEarlyS5, "ok").
		String()
	env.WriteClaudeSession(t, "proj", "keep.jsonl", content)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "keep", 2)

	// Remove all session files to simulate empty discovery.
	entries, err := os.ReadDir(
		filepath.Join(env.ClaudeDir, "proj"),
	)
	require.NoError(t, err, "reading dir")
	for _, e := range entries {
		p := filepath.Join(env.ClaudeDir, "proj", e.Name())
		os.Remove(p)
	}

	stats := env.Engine.ResyncAll(t.Context(), nil)

	// Swap must be aborted.
	hasAbortWarning := false
	for _, w := range stats.Warnings {
		if strings.Contains(w, "resync aborted") {
			hasAbortWarning = true
		}
	}
	assert.True(t, hasAbortWarning, "expected abort when discovery returns zero files "+"but old DB has sessions")

	// Original data must be preserved.
	syncenv.AssertSessionMessageCount(t, env.DB, "keep", 2)
}

// TestResyncAllKiroSQLiteOnly verifies that current-store Kiro
// sessions do not trip the empty-discovery guard simply because
// they are DB-backed rather than JSONL-backed.
func TestResyncAllKiroSQLiteOnly(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKiro)
	ks := syncenv.CreateKiroSQLiteDB(t, env.KiroDir)
	ks.AddSession(
		t, "/home/user/code/kiro-app", "kiro-resync-only",
		syncenv.ReadKiroSQLiteFixture(t, "standard_payload.json"),
		1779012000000, 1779012030000,
	)

	env.Engine.SyncAll(t.Context(), nil)
	agentviewID := "kiro:kiro-resync-only"
	syncenv.AssertSessionMessageCount(t, env.DB, agentviewID, 4)

	stats := env.Engine.ResyncAll(t.Context(), nil)
	for _, w := range stats.Warnings {
		require.NotContains(t, w, "resync aborted", "ResyncAll aborted for Kiro SQLite-only dataset: %s", w)
	}
	require.NotZero(t, stats.Synced, "expected Kiro SQLite sessions to be synced")
	syncenv.AssertSessionMessageCount(t, env.DB, agentviewID, 4)
}

func TestResyncAllMixedOpenCodeRootsKeepsSQLiteFallback(t *testing.T) {
	t.Parallel()
	storageBase := t.TempDir()
	storageRoot := filepath.Join(storageBase, "storage#root")
	sqliteRoot := t.TempDir()
	err := os.MkdirAll(filepath.Join(
		storageRoot, "storage", "session", "global",
	), 0o755)
	require.NoError(t, err, "mkdir storage root")

	env := syncenv.Setup(
		t, WithOpenCodeDirs([]string{storageRoot, sqliteRoot}),
	)

	oc := syncenv.CreateOpenCodeDB(t, sqliteRoot)
	oc.AddProject(t, "proj-1", "/home/user/code/myapp")

	sessionID := "oc-resync-sqlite-fallback"
	var timeCreated int64 = 1704067200000
	var timeUpdated int64 = 1704067205000

	oc.AddSession(
		t, sessionID, "proj-1",
		timeCreated, timeUpdated,
	)
	oc.AddMessage(
		t, "msg-u1", sessionID, "user", timeCreated,
	)
	oc.AddMessage(
		t, "msg-a1", sessionID, "assistant",
		timeCreated+1,
	)
	oc.AddTextPart(
		t, "part-u1", sessionID, "msg-u1",
		"hello sqlite fallback", timeCreated,
	)
	oc.AddTextPart(
		t, "part-a1", sessionID, "msg-a1",
		"hi sqlite fallback", timeCreated+1,
	)

	env.Engine.SyncAll(t.Context(), nil)
	agentviewID := "opencode:" + sessionID
	syncenv.AssertSessionMessageCount(t, env.DB, agentviewID, 2)

	stats := env.Engine.ResyncAll(t.Context(), nil)

	for _, w := range stats.Warnings {
		require.NotContains(t, w, "resync aborted", "ResyncAll aborted for mixed OpenCode roots: %s", w)
	}
	require.NotZero(t, stats.Synced, "expected SQLite fallback OpenCode session to be synced")

	syncenv.AssertSessionMessageCount(t, env.DB, agentviewID, 2)
	assertMessageContent(
		t, env.DB, agentviewID,
		"hello sqlite fallback",
		"hi sqlite fallback",
	)
}

func TestResyncAllOpenCodeStorageArchiveHandlesSQLiteFallbackFreshness(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	staleSessionID := "oc-storage-to-stale-sqlite"
	storage.AddSession(
		t, "global", staleSessionID,
		"/home/user/code/myapp", "Storage Then Stale SQLite",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, staleSessionID, "msg-stale-u1", "user",
		1704067200000, nil,
	)
	storage.AddTextPart(
		t, staleSessionID, "msg-stale-u1", "part-stale-u1",
		"hello stale storage", 1704067200000,
	)
	newerSessionID := "oc-storage-to-newer-sqlite"
	storage.AddSession(
		t, "global", newerSessionID,
		"/home/user/code/myapp", "Storage Then Newer SQLite",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, newerSessionID, "msg-newer-u1", "user",
		1704067200000, nil,
	)
	storage.AddTextPart(
		t, newerSessionID, "msg-newer-u1", "part-newer-u1",
		"hello newer storage", 1704067200000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 2,
		Synced:        2,
		Skipped:       0,
	})

	err := os.RemoveAll(
		filepath.Join(env.OpencodeDir, "storage"),
	)
	require.NoError(t, err, "remove storage tree")

	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "proj-1", "/home/user/code/myapp")
	oc.AddSession(
		t, staleSessionID, "proj-1",
		1704067200000, 1704067209000,
	)
	oc.AddMessage(
		t, "msg-stale-u1", staleSessionID, "user",
		1704067200000,
	)
	oc.AddTextPart(
		t, "part-stale-u1", staleSessionID, "msg-stale-u1",
		"hello stale sqlite fallback", 1704067200000,
	)

	sqliteUpdatedAt := time.Now().Add(2 * time.Second).UnixMilli()
	oc.AddSession(
		t, newerSessionID, "proj-1",
		1704067200000, sqliteUpdatedAt,
	)
	oc.AddMessage(
		t, "msg-newer-u1", newerSessionID, "user",
		1704067200000,
	)
	oc.AddTextPart(
		t, "part-newer-u1", newerSessionID, "msg-newer-u1",
		"hello newer sqlite fallback", 1704067200000,
	)

	stats := env.Engine.ResyncAll(t.Context(), nil)
	for _, w := range stats.Warnings {
		require.NotContains(t, w, "resync aborted", "ResyncAll aborted for storage->sqlite freshness: %s", w)
	}
	require.NotZero(t, stats.Synced, "expected newer sqlite fallback to be synced")

	assertMessageContent(
		t, env.DB, "opencode:"+staleSessionID,
		"hello stale storage",
	)
	assertMessageContent(
		t, env.DB, "opencode:"+newerSessionID,
		"hello newer sqlite fallback",
	)
}

func TestResyncAllKiloStorageArchivePreservesStaleSQLiteFallback(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentKilo)
	storage := syncenv.CreateOpenCodeStorageFixture(t, env.KiloDir)

	sessionID := "kilo-storage-to-sqlite"
	storage.AddSession(
		t, "global", sessionID,
		"/home/user/code/kilo-app", "Storage Then SQLite",
		1704067200000, 1704067205000,
	)
	storage.AddMessage(
		t, sessionID, "msg-u1", "user",
		1704067200000, nil,
	)
	storage.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"hello kilo storage", 1704067200000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	err := os.RemoveAll(
		filepath.Join(env.KiloDir, "storage"),
	)
	require.NoError(t, err, "remove storage tree")

	sqlite := syncenv.CreateKiloDB(t, env.KiloDir)
	sqlite.AddProject(t, "proj-1", "/home/user/code/kilo-app")
	sqlite.AddSession(
		t, sessionID, "proj-1",
		1704067200000, 1704067209000,
	)
	sqlite.AddMessage(
		t, "msg-u1", sessionID, "user",
		1704067200000,
	)
	sqlite.AddTextPart(
		t, "part-u1", sessionID, "msg-u1",
		"hello kilo sqlite fallback", 1704067200000,
	)

	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "ResyncAll aborted for Kilo storage archive")
	for _, w := range stats.Warnings {
		require.NotContains(t, w, "resync aborted", "ResyncAll aborted for Kilo storage->sqlite fallback: %s", w)
	}
	require.Equal(t, 0, stats.Synced, "stats.Synced = %d, want 0", stats.Synced)

	assertMessageContent(
		t, env.DB, "kilo:"+sessionID,
		"hello kilo storage",
	)

	sqliteOnlyID := "kilo-sqlite-only"
	sqlite.AddSession(
		t, sqliteOnlyID, "proj-1",
		1704067210000, 1704067215000,
	)
	sqlite.AddMessage(
		t, "sqlite-only-msg-a1", sqliteOnlyID, "assistant",
		1704067211000,
	)
	sqlite.AddTextPart(
		t, "sqlite-only-part-a1", sqliteOnlyID, "sqlite-only-msg-a1",
		"sqlite-only kilo reply", 1704067211000,
	)

	stats = env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "ResyncAll aborted for Kilo SQLite-only session")
	for _, w := range stats.Warnings {
		require.NotContains(t, w, "resync aborted", "ResyncAll aborted for Kilo SQLite-only session: %s", w)
	}
	require.NotZero(t, stats.Synced, "expected Kilo SQLite-only session to be synced")
	assertMessageContent(
		t, env.DB, "kilo:"+sqliteOnlyID,
		"sqlite-only kilo reply",
	)
	assertMessageContent(
		t, env.DB, "kilo:"+sessionID,
		"hello kilo storage",
	)
}

func TestResyncAllOpenCodeStorageMissingMessagePreservesArchive(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)
	oc := syncenv.CreateOpenCodeStorageFixture(t, env.OpencodeDir)

	sessionID := "oc-resync-missing-message"
	sessionPath := oc.AddSession(
		t, "global", sessionID,
		"/home/user/code/myapp", "Resync Missing Message",
		1704067200000, 1704067205000,
	)
	oc.AddMessage(
		t, sessionID, "msg-u1", "user",
		1704067200000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-u1", "part-u1",
		"question", 1704067200000,
	)
	messagePath := oc.AddMessage(
		t, sessionID, "msg-a1", "assistant",
		1704067201000, nil,
	)
	oc.AddTextPart(
		t, sessionID, "msg-a1", "part-a1",
		"answer", 1704067201000,
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1,
		Synced:        1,
		Skipped:       0,
	})

	require.NoError(t, os.Remove(messagePath), "remove message file")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sessionPath, future, future), "touch session path")

	stats := env.Engine.ResyncAll(t.Context(), nil)
	for _, w := range stats.Warnings {
		require.NotContains(t, w, "resync aborted", "ResyncAll aborted for missing OpenCode message: %s", w)
	}

	assertMessageContent(
		t, env.DB, "opencode:"+sessionID,
		"question", "answer",
	)
}

// TestResyncAllAbortsMixedSourceEmptyFiles verifies that
// ResyncAll aborts when the old DB has both file-backed and
// OpenCode sessions but file discovery returns zero (e.g.
// file dirs temporarily inaccessible). OpenCode sync
// succeeding must not mask the loss of file-backed sessions.
func TestResyncAllAbortsMixedSourceEmptyFiles(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Seed file-backed sessions.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "file session").
		AddClaudeAssistant(syncenv.TsEarlyS5, "file reply").
		String()
	env.WriteClaudeSession(
		t, "proj", "mixed-file.jsonl", content,
	)

	// Seed OpenCode sessions.
	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "proj-1", "/home/user/code/myapp")

	sessionID := "oc-mixed"
	var timeCreated int64 = 1704067200000
	var timeUpdated int64 = 1704067205000

	oc.AddSession(
		t, sessionID, "proj-1",
		timeCreated, timeUpdated,
	)
	oc.AddMessage(
		t, "msg-u1", sessionID, "user", timeCreated,
	)
	oc.AddMessage(
		t, "msg-a1", sessionID, "assistant",
		timeCreated+1,
	)
	oc.AddTextPart(
		t, "part-u1", sessionID, "msg-u1",
		"oc question", timeCreated,
	)
	oc.AddTextPart(
		t, "part-a1", sessionID, "msg-a1",
		"oc answer", timeCreated+1,
	)

	// Initial sync: both sources.
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "mixed-file", 2)
	syncenv.AssertSessionMessageCount(
		t, env.DB, "opencode:"+sessionID, 2,
	)

	// Remove all file-based sessions to simulate empty
	// file discovery. OpenCode data remains.
	entries, err := os.ReadDir(
		filepath.Join(env.ClaudeDir, "proj"),
	)
	require.NoError(t, err, "reading dir")
	for _, e := range entries {
		p := filepath.Join(env.ClaudeDir, "proj", e.Name())
		os.Remove(p)
	}

	stats := env.Engine.ResyncAll(t.Context(), nil)

	// Must abort: file-backed sessions would be lost.
	hasAbortWarning := false
	for _, w := range stats.Warnings {
		if strings.Contains(w, "resync aborted") {
			hasAbortWarning = true
		}
	}
	assert.True(t, hasAbortWarning, "expected abort when file dirs are empty "+"but old DB has file-backed sessions")

	// Both file-backed and OpenCode data preserved.
	syncenv.AssertSessionMessageCount(t, env.DB, "mixed-file", 2)
	syncenv.AssertSessionMessageCount(
		t, env.DB, "opencode:"+sessionID, 2,
	)
}

// TestNewEngineDefensiveCopy verifies that NewEngine deep-copies
// the AgentDirs map so that external mutations after construction
// do not affect the engine's behavior.
func TestNewEngineDefensiveCopy(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	claudeDir := t.TempDir()
	database := dbtest.OpenTestDB(t)

	dirs := map[parser.AgentType][]string{
		parser.AgentClaude: {claudeDir},
	}
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: dirs,
		Machine:   "local",
	})

	// Write a session the engine should find.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "hello").
		String()
	path := filepath.Join(
		claudeDir, "proj", "copy-test.jsonl",
	)
	dbtest.WriteTestFile(t, path, []byte(content))

	// Mutate the original map after construction: clear
	// the Claude dirs and add a bogus entry.
	dirs[parser.AgentClaude] = nil
	dirs[parser.AgentCodex] = []string{"/bogus"}

	// Engine should still find the session via its own copy.
	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced, "Synced = %d, want 1 (engine used mutated map)", stats.Synced)
	syncenv.AssertSessionMessageCount(t, database, "copy-test", 1)

	// Verify slice-level aliasing is also prevented.
	// Build a fresh engine where we mutate an element
	// inside the original slice (not replace the slice).
	claudeDir2 := t.TempDir()
	sliceDirs := []string{claudeDir2}
	dirs2 := map[parser.AgentType][]string{
		parser.AgentClaude: sliceDirs,
	}
	db2 := dbtest.OpenTestDB(t)
	engine2 := sync.NewEngine(t.Context(), db2, sync.EngineConfig{
		AgentDirs: dirs2,
		Machine:   "local",
	})

	content2 := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "slice test").
		String()
	path2 := filepath.Join(
		claudeDir2, "proj", "slice-test.jsonl",
	)
	dbtest.WriteTestFile(t, path2, []byte(content2))

	// Mutate the element inside the original slice.
	sliceDirs[0] = "/nonexistent"

	stats2 := engine2.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats2.Synced, "Synced = %d, want 1 (engine used aliased slice)", stats2.Synced)
	syncenv.AssertSessionMessageCount(t, db2, "slice-test", 1)
}

// TestSyncPathsClaudeFallsThrough verifies that a file under
// a Claude root that fails the subagent shape check (non-agent-
// prefix in a subagents dir) is still checked against later
// agents when roots overlap.
func TestSyncPathsClaudeFallsThrough(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	// Claude root contains a path that looks like a subagent
	// dir but the file doesn't have an agent- prefix. The Amp
	// root is nested so the same file matches Amp's structure.
	parent := t.TempDir()
	claudeDir := parent
	// Amp root: <claudeDir>/proj/sess/subagents
	ampDir := filepath.Join(
		claudeDir, "proj", "sess", "subagents",
	)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
			parser.AgentAmp:    {ampDir},
		},
		Machine: "local",
	})

	content := `{"id":"T-019ca26f-eeee-dddd-cccc-bbbbbbbbbbbb","created":1704103200000,"title":"Claude overlap","env":{"initial":{"trees":[{"displayName":"proj"}]}},"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]},{"role":"assistant","content":[{"type":"text","text":"hi"}]}]}`

	// This path is 4 parts under claudeDir
	// (proj/sess/subagents/T-*.json) and matches the
	// subagent shape check, but the filename doesn't start
	// with "agent-", so Claude rejects it. It should fall
	// through to Amp.
	ampPath := filepath.Join(
		ampDir,
		"T-019ca26f-eeee-dddd-cccc-bbbbbbbbbbbb.json",
	)
	dbtest.WriteTestFile(t, ampPath, []byte(content))

	engine.SyncPaths([]string{ampPath})

	syncenv.AssertSessionState(
		t, database,
		"amp:T-019ca26f-eeee-dddd-cccc-bbbbbbbbbbbb",
		func(sess *db.Session) {
			assert.Equal(t, "amp", sess.Agent, "agent = %q, want amp", sess.Agent)
		},
	)
}

// TestSyncPathsClassifyFallsThrough verifies that a file
// under a Cursor root that doesn't match the Cursor transcript
// structure is still checked against later agents (e.g. Amp).
// Before the fix, the Cursor block returned false immediately,
// preventing any subsequent agent from matching.
func TestSyncPathsClassifyFallsThrough(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	// Use a shared parent dir so both agent roots overlap:
	// cursorDir = parent/cursor
	// ampDir    = parent/cursor/nested-amp
	// A valid Amp file under ampDir also lives under
	// cursorDir but doesn't match the Cursor structure.
	parent := t.TempDir()
	cursorDir := filepath.Join(parent, "cursor")
	ampDir := filepath.Join(cursorDir, "nested-amp")

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCursor: {cursorDir},
			parser.AgentAmp:    {ampDir},
		},
		Machine: "local",
	})

	content := `{"id":"T-019ca26f-ffff-aaaa-bbbb-cccccccccccc","created":1704103200000,"title":"Overlap test","env":{"initial":{"trees":[{"displayName":"proj"}]}},"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]},{"role":"assistant","content":[{"type":"text","text":"hi"}]}]}`

	ampPath := filepath.Join(
		ampDir,
		"T-019ca26f-ffff-aaaa-bbbb-cccccccccccc.json",
	)
	dbtest.WriteTestFile(t, ampPath, []byte(content))

	engine.SyncPaths([]string{ampPath})

	syncenv.AssertSessionState(
		t, database,
		"amp:T-019ca26f-ffff-aaaa-bbbb-cccccccccccc",
		func(sess *db.Session) {
			assert.Equal(t, "amp", sess.Agent, "agent = %q, want amp", sess.Agent)
		},
	)
}

func TestSyncPathsVSCodeCopilotJSONLPriority(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	dir := t.TempDir()
	vscDir := filepath.Join(dir, "vscode")
	chatDir := filepath.Join(
		vscDir, "workspaceStorage", "abc123",
		"chatSessions",
	)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentVSCodeCopilot: {vscDir},
		},
		Machine: "local",
	})

	uuid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	session := fmt.Sprintf(
		`{"version":1,"sessionId":"%s",`+
			`"creationDate":1704103200000,`+
			`"lastMessageDate":1704103260000,`+
			`"requests":[{"requestId":"r1",`+
			`"message":{"text":"hello"},`+
			`"response":[{"value":"hi"}],`+
			`"timestamp":1704103200000}]}`,
		uuid,
	)

	jsonPath := filepath.Join(chatDir, uuid+".json")
	jsonlPath := filepath.Join(chatDir, uuid+".jsonl")
	dbtest.WriteTestFile(t, jsonPath, []byte(session))
	dbtest.WriteTestFile(
		t, jsonlPath,
		[]byte(`{"kind":0,"v":`+session+`}`),
	)

	// Sync the .json path; classifier should skip it
	// because a .jsonl sibling exists.
	engine.SyncPaths([]string{jsonPath})

	ctx := t.Context()
	page, err := database.ListSessions(
		ctx, db.SessionFilter{Limit: 10},
	)
	require.NoError(t, err)
	assert.Empty(t, page.Sessions, "expected 0 sessions (.json skipped), got %d", len(page.Sessions))
}

func TestSyncPathsVSCodeCopilotWorkspaceMetadataRefreshesProject(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	dir := t.TempDir()
	vscDir := filepath.Join(dir, "vscode")
	hashDir := filepath.Join(vscDir, "workspaceStorage", "abc123")
	chatDir := filepath.Join(hashDir, "chatSessions")
	workspacePath := filepath.Join(hashDir, "workspace.json")

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentVSCodeCopilot: {vscDir},
		},
		Machine: "local",
	})

	writeWorkspace := func(name string) {
		t.Helper()
		dbtest.WriteTestFile(t, workspacePath, fmt.Appendf(nil,
			`{"folder":"file:///Users/alice/code/%s"}`,
			name,
		))
	}

	uuid := "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
	session := fmt.Sprintf(
		`{"version":1,"sessionId":"%s",`+
			`"creationDate":1704103200000,`+
			`"lastMessageDate":1704103260000,`+
			`"requests":[{"requestId":"r1",`+
			`"message":{"text":"hello"},`+
			`"response":[{"value":"hi"}],`+
			`"timestamp":1704103200000}]}`,
		uuid,
	)
	jsonlPath := filepath.Join(chatDir, uuid+".jsonl")

	writeWorkspace("one")
	dbtest.WriteTestFile(
		t, jsonlPath,
		[]byte(`{"kind":0,"v":`+session+`}`),
	)

	engine.SyncPaths([]string{jsonlPath})
	syncenv.AssertSessionState(
		t, database, "vscode-copilot:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "one", sess.Project)
		},
	)

	info, err := os.Stat(jsonlPath)
	require.NoError(t, err, "stat vscode copilot session")
	engine.InjectSkipCache(map[string]int64{
		jsonlPath: info.ModTime().UnixNano(),
	})

	writeWorkspace("two")
	engine.SyncPaths([]string{workspacePath})
	syncenv.AssertSessionState(
		t, database, "vscode-copilot:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "two", sess.Project)
		},
	)

	writeWorkspace("three")
	engine.SyncPaths([]string{jsonlPath, workspacePath})
	syncenv.AssertSessionState(
		t, database, "vscode-copilot:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "three", sess.Project)
		},
	)
}

func TestSyncPathsVSCodeCopilotPersistsUsageEvents(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	dir := t.TempDir()
	vscDir := filepath.Join(dir, "vscode")
	chatDir := filepath.Join(
		vscDir, "workspaceStorage", "abc123",
		"chatSessions",
	)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentVSCodeCopilot: {vscDir},
		},
		Machine: "local",
	})

	uuid := "cccccccc-dddd-eeee-ffff-000000000000"
	session := fmt.Sprintf(
		`{"version":3,"sessionId":"%s",`+
			`"creationDate":1704103200000,`+
			`"lastMessageDate":1704103260000,`+
			`"requests":[{"requestId":"r1",`+
			`"message":{"text":"hello"},`+
			`"response":[{"value":"hi"}],`+
			`"timestamp":1704103200000,`+
			`"modelId":"copilot/claude-opus-4.8",`+
			`"result":{"metadata":{`+
			`"promptTokens":12,`+
			`"outputTokens":3,`+
			`"resolvedModel":"claude-opus-4-8"}}}]}`,
		uuid,
	)
	jsonPath := filepath.Join(chatDir, uuid+".json")
	dbtest.WriteTestFile(t, jsonPath, []byte(session))

	engine.SyncPaths([]string{jsonPath})

	ctx := t.Context()
	sessionID := "vscode-copilot:" + uuid
	events, err := database.GetUsageEvents(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "vscode-copilot", events[0].Source)
	assert.Equal(t, "claude-opus-4-8", events[0].Model)
	assert.Equal(t, 12, events[0].InputTokens)
	assert.Equal(t, 3, events[0].OutputTokens)

	require.NoError(t, engine.SyncSingleSession(sessionID))
	events, err = database.GetUsageEvents(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, "claude-opus-4-8", events[0].Model)
}

func TestCopilotRetriesInterruptedSplit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	body, err := os.ReadFile(filepath.Join("..", "parser", "testdata", "data-version-corpus", "copilot", "session-state", "delegated.jsonl"))
	require.NoError(t, err)
	dbtest.WriteTestFile(t, filepath.Join(root, "session-state", "delegated.jsonl"), body)
	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{Machine: "local", AgentDirs: map[parser.AgentType][]string{parser.AgentCopilot: {root}}}
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TRIGGER fail_child BEFORE INSERT ON sessions
			WHEN NEW.id = 'copilot:delegated:subagent:worker' BEGIN SELECT RAISE(FAIL, 'child write failed'); END`)
		return err
	}))
	engine := sync.NewEngine(ctx, database, cfg)
	failed := engine.SyncAll(ctx, nil)
	engine.Close()
	require.Equal(t, 1, failed.Failed)
	parent, err := database.GetSession(ctx, "copilot:delegated")
	require.NoError(t, err)
	require.NotNil(t, parent)
	assert.Less(t, parent.DataVersion, db.CurrentDataVersion())

	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DROP TRIGGER fail_child`)
		return err
	}))
	restarted := sync.NewEngine(ctx, database, cfg)
	t.Cleanup(restarted.Close)
	require.Zero(t, restarted.SyncAll(ctx, nil).Failed)
	messages := syncenv.FetchMessages(t, database, "copilot:delegated:subagent:worker")
	require.Len(t, messages, 2)
	assert.Equal(t, "Looks good", messages[1].Content)
	assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(ctx, parent.ID))
	assert.Zero(t, restarted.SyncAll(ctx, nil).Synced)
}

func TestSyncPathsCopilotUsesAssistantOutputFallback(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	root := t.TempDir()
	sessionID := "cccccccc-dddd-eeee-ffff-000000000000"
	path := filepath.Join(root, "session-state", sessionID, "events.jsonl")
	dbtest.WriteTestFile(t, path, []byte(strings.Join([]string{
		`{"type":"session.start","data":{"sessionId":"` + sessionID + `"},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"hi","model":"claude-sonnet-4.6","outputTokens":42},"timestamp":"2026-06-15T10:00:02Z"}`,
	}, "\n")+"\n"))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCopilot: {root},
		},
		Machine: "local",
	})

	engine.SyncPaths([]string{path})

	events, err := database.GetUsageEvents(t.Context(), "copilot:"+sessionID)
	require.NoError(t, err)
	assert.Empty(t, events, "fallback is stored on the assistant message")

	daily, err := database.GetDailyUsage(t.Context(), usagedb.UsageFilter{
		From:     "2026-06-15",
		To:       "2026-06-15",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 42, daily.Totals.OutputTokens)
	assert.Equal(t, []string{"claude-sonnet-4-6"}, daily.Daily[0].ModelsUsed)
}

func TestSyncPathsCopilotShutdownUsageSuppressesAssistantFallback(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	root := t.TempDir()
	sessionID := "dddddddd-eeee-ffff-0000-000000000000"
	path := filepath.Join(root, "session-state", sessionID, "events.jsonl")
	dbtest.WriteTestFile(t, path, []byte(strings.Join([]string{
		`{"type":"session.start","data":{"sessionId":"` + sessionID + `"},"timestamp":"2026-06-15T10:00:00Z"}`,
		`{"type":"user.message","data":{"content":"hello"},"timestamp":"2026-06-15T10:00:01Z"}`,
		`{"type":"assistant.message","data":{"content":"hi","model":"claude-sonnet-4.6","outputTokens":42},"timestamp":"2026-06-15T10:00:02Z"}`,
		`{"type":"session.shutdown","data":{"modelMetrics":{"claude-sonnet-4.6":{"usage":{"inputTokens":100,"outputTokens":50}}}},"timestamp":"2026-06-15T10:01:00Z"}`,
	}, "\n")+"\n"))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCopilot: {root},
		},
		Machine: "local",
	})

	engine.SyncPaths([]string{path})

	daily, err := database.GetDailyUsage(t.Context(), usagedb.UsageFilter{
		From:     "2026-06-15",
		To:       "2026-06-15",
		Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 50, daily.Totals.OutputTokens,
		"authoritative shutdown totals must replace assistant fallback data")
}

func TestSyncPathsPositronJSONLPriority(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	dir := t.TempDir()
	positronDir := filepath.Join(dir, "positron")
	chatDir := filepath.Join(
		positronDir, "workspaceStorage", "abc123",
		"chatSessions",
	)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPositron: {positronDir},
		},
		Machine: "local",
	})

	uuid := "cccccccc-dddd-eeee-ffff-aaaaaaaaaaaa"
	session := fmt.Sprintf(
		`{"version":1,"sessionId":"%s",`+
			`"creationDate":1704103200000,`+
			`"lastMessageDate":1704103260000,`+
			`"requests":[{"requestId":"r1",`+
			`"message":{"text":"hello"},`+
			`"response":[{"value":"hi"}],`+
			`"timestamp":1704103200000}]}`,
		uuid,
	)

	jsonPath := filepath.Join(chatDir, uuid+".json")
	jsonlPath := filepath.Join(chatDir, uuid+".jsonl")
	dbtest.WriteTestFile(t, jsonPath, []byte(session))
	dbtest.WriteTestFile(
		t, jsonlPath,
		[]byte(`{"kind":0,"v":`+session+`}`),
	)

	engine.SyncPaths([]string{jsonPath})

	page, err := database.ListSessions(
		t.Context(), db.SessionFilter{Limit: 10},
	)
	require.NoError(t, err)
	assert.Empty(t, page.Sessions, "expected 0 sessions (.json skipped), got %d", len(page.Sessions))
}

func TestSyncAllPositronJSONLPriority(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	dir := t.TempDir()
	positronDir := filepath.Join(dir, "positron")
	hashDir := filepath.Join(positronDir, "workspaceStorage", "abc123")
	chatDir := filepath.Join(hashDir, "chatSessions")

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPositron: {positronDir},
		},
		Machine: "local",
	})

	uuid := "cccccccc-dddd-eeee-ffff-bbbbbbbbbbbb"
	jsonSession := fmt.Sprintf(
		`{"version":1,"sessionId":"%s",`+
			`"creationDate":1704103200000,`+
			`"lastMessageDate":1704103260000,`+
			`"requests":[{"requestId":"r1",`+
			`"message":{"text":"json fallback"},`+
			`"response":[{"value":"json response"}],`+
			`"timestamp":1704103200000}]}`,
		uuid,
	)
	jsonlSession := fmt.Sprintf(
		`{"version":1,"sessionId":"%s",`+
			`"creationDate":1704103200000,`+
			`"lastMessageDate":1704103260000,`+
			`"requests":[{"requestId":"r1",`+
			`"message":{"text":"jsonl preferred"},`+
			`"response":[{"value":"jsonl response"}],`+
			`"timestamp":1704103200000}]}`,
		uuid,
	)

	jsonPath := filepath.Join(chatDir, uuid+".json")
	jsonlPath := filepath.Join(chatDir, uuid+".jsonl")
	dbtest.WriteTestFile(t, jsonPath, []byte(jsonSession))
	dbtest.WriteTestFile(
		t, jsonlPath,
		[]byte(`{"kind":0,"v":`+jsonlSession+`}`),
	)

	stats := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, stats.Synced, "synced = %d, want 1", stats.Synced)

	sess, err := database.GetSession(t.Context(), "positron:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	syncenv.AssertSessionMessageCount(t, database, "positron:"+uuid, 2)
	msgs := syncenv.FetchMessages(t, database, "positron:"+uuid)
	require.NotEmpty(t, msgs)
	assert.Equal(t, "jsonl preferred", msgs[0].Content)
}

func TestSyncPathsPositronWorkspaceMetadataRefreshesProject(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	dir := t.TempDir()
	positronDir := filepath.Join(dir, "positron")
	hashDir := filepath.Join(positronDir, "workspaceStorage", "abc123")
	chatDir := filepath.Join(hashDir, "chatSessions")
	workspacePath := filepath.Join(hashDir, "workspace.json")

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPositron: {positronDir},
		},
		Machine: "local",
	})

	writeWorkspace := func(name string) {
		t.Helper()
		dbtest.WriteTestFile(t, workspacePath, fmt.Appendf(nil,
			`{"folder":"file:///Users/alice/code/%s"}`,
			name,
		))
	}

	uuid := "dddddddd-eeee-ffff-aaaa-bbbbbbbbbbbb"
	session := fmt.Sprintf(
		`{"version":1,"sessionId":"%s",`+
			`"creationDate":1704103200000,`+
			`"lastMessageDate":1704103260000,`+
			`"requests":[{"requestId":"r1",`+
			`"message":{"text":"hello"},`+
			`"response":[{"value":"hi"}],`+
			`"timestamp":1704103200000}]}`,
		uuid,
	)
	jsonlPath := filepath.Join(chatDir, uuid+".jsonl")

	writeWorkspace("one")
	dbtest.WriteTestFile(
		t, jsonlPath,
		[]byte(`{"kind":0,"v":`+session+`}`),
	)

	engine.SyncPaths([]string{jsonlPath})
	syncenv.AssertSessionState(
		t, database, "positron:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "one", sess.Project)
		},
	)

	info, err := os.Stat(jsonlPath)
	require.NoError(t, err, "stat positron session")
	engine.InjectSkipCache(map[string]int64{
		jsonlPath: info.ModTime().UnixNano(),
	})

	writeWorkspace("two")
	engine.SyncPaths([]string{workspacePath})
	syncenv.AssertSessionState(
		t, database, "positron:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "two", sess.Project)
		},
	)

	writeWorkspace("three")
	engine.SyncPaths([]string{jsonlPath, workspacePath})
	syncenv.AssertSessionState(
		t, database, "positron:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "three", sess.Project)
		},
	)
}

func TestSyncAllSincePositronWorkspaceMetadataRefreshesProject(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	dir := t.TempDir()
	positronDir := filepath.Join(dir, "positron")
	hashDir := filepath.Join(positronDir, "workspaceStorage", "abc123")
	chatDir := filepath.Join(hashDir, "chatSessions")
	workspacePath := filepath.Join(hashDir, "workspace.json")

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPositron: {positronDir},
		},
		Machine: "local",
	})

	writeWorkspace := func(name string) {
		t.Helper()
		dbtest.WriteTestFile(t, workspacePath, fmt.Appendf(nil,
			`{"folder":"file:///Users/alice/code/%s"}`,
			name,
		))
	}

	uuid := "dddddddd-eeee-ffff-aaaa-cccccccccccc"
	session := fmt.Sprintf(
		`{"version":1,"sessionId":"%s",`+
			`"creationDate":1704103200000,`+
			`"lastMessageDate":1704103260000,`+
			`"requests":[{"requestId":"r1",`+
			`"message":{"text":"hello"},`+
			`"response":[{"value":"hi"}],`+
			`"timestamp":1704103200000}]}`,
		uuid,
	)
	jsonlPath := filepath.Join(chatDir, uuid+".jsonl")

	writeWorkspace("one")
	dbtest.WriteTestFile(
		t, jsonlPath,
		[]byte(`{"kind":0,"v":`+session+`}`),
	)
	initialTime := time.Now().Add(-time.Minute).Truncate(time.Second)
	require.NoError(t, os.Chtimes(jsonlPath, initialTime, initialTime))
	require.NoError(t, os.Chtimes(workspacePath, initialTime, initialTime))

	engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionState(
		t, database, "positron:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "one", sess.Project)
		},
	)

	oldTime := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(jsonlPath, oldTime, oldTime), "chtimes session")
	require.NoError(t, os.Chtimes(workspacePath, oldTime, oldTime), "chtimes workspace")
	cutoff := time.Now().Add(-1 * time.Hour)

	writeWorkspace("two")
	// Equal composite size and mtime must still expose changed workspace content.
	require.NoError(t, os.Chtimes(workspacePath, initialTime, initialTime))
	stats := engine.SyncAllSince(t.Context(), cutoff, nil)
	assert.Equal(t, 1, stats.Synced, "synced = %d, want 1", stats.Synced)

	syncenv.AssertSessionState(
		t, database, "positron:"+uuid,
		func(sess *db.Session) {
			assert.Equal(t, "two", sess.Project)
		},
	)
}

func TestPiSessionIntegration(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	// Build a temp pi session directory:
	//   <piDir>/<encoded-cwd>/<session-id>.jsonl
	piDir := t.TempDir()
	cwdSubdir := filepath.Join(piDir, "--Users-alice-code-my-project")
	require.NoError(t, os.MkdirAll(cwdSubdir, 0o755))

	// Use the existing pi session fixture from the parser testdata.
	// The fixture has id="pi-test-session-uuid".
	fixtureDir := filepath.Join("..", "parser", "testdata", "pi")
	fixtureContent, err := os.ReadFile(
		filepath.Join(fixtureDir, "session.jsonl"),
	)
	require.NoError(t, err, "reading pi fixture")

	sessionFile := filepath.Join(cwdSubdir, "pi-test-session-uuid.jsonl")
	dbtest.WriteTestFile(t, sessionFile, fixtureContent)

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentPi: {piDir},
		},
		Machine: "local",
	})

	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced, "expected 1 synced session, got %d (failed=%d)", stats.Synced, stats.Failed)

	syncenv.AssertSessionState(t, database, "pi:pi-test-session-uuid",
		func(sess *db.Session) {
			assert.Equal(t, "pi", sess.Agent, "agent = %q, want %q", sess.Agent, "pi")
			// The fixture has 2 real user messages. model_change and
			// compaction entries must not inflate the count after
			// postFilterCounts re-counts role="user" messages.
			assert.Equal(t, 2, sess.UserMessageCount, "UserMessageCount = %d, want 2", sess.UserMessageCount)
		},
	)

	// FindSourceFile should locate pi sessions via the "pi:" prefix.
	src := engine.FindSourceFile(t.Context(), "pi:pi-test-session-uuid")
	assert.NotEmpty(t, src, "FindSourceFile returned empty for pi session")

	// SyncSingleSession should work for pi sessions.
	require.NoError(t, engine.SyncSingleSession("pi:pi-test-session-uuid"), "SyncSingleSession pi")
	syncenv.AssertSessionState(t, database, "pi:pi-test-session-uuid",
		func(sess *db.Session) {
			assert.Equal(t, "pi", sess.Agent, "after SyncSingleSession: agent = %q, want %q", sess.Agent, "pi")
		},
	)
}

func TestOMPSyncAllAndChangedPathUseProvider(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	path := env.WriteSession(
		t,
		env.OmpDir,
		filepath.Join("encoded-cwd", "omp-sync.jsonl"),
		syncenv.PiLikeProviderFixture("omp-sync", "/Users/alice/code/omp-app"),
	)

	syncenv.RunSyncAndAssert(t, env.Engine, sync.SyncStats{
		TotalSessions: 1, Synced: 1,
	})
	syncenv.AssertSessionState(t, env.DB, "omp:omp-sync", func(sess *db.Session) {
		assert.Equal(t, "omp", sess.Agent)
		assert.Equal(t, "omp_app", sess.Project)
	})
	assert.Equal(t, path, env.Engine.FindSourceFile(t.Context(), "omp:omp-sync"))

	updated := syncenv.PiLikeProviderFixture("omp-sync", "/Users/alice/code/omp-renamed")
	dbtest.WriteTestFile(t, path, []byte(updated))
	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionState(t, env.DB, "omp:omp-sync", func(sess *db.Session) {
		assert.Equal(t, "omp", sess.Agent)
		assert.Equal(t, "omp_renamed", sess.Project)
	})
}

func TestIncrementalSync_ClaudeAppend(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Initial sync: one user message.
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("hello", syncenv.TsZero),
	)
	path := env.WriteClaudeSession(
		t, "proj", "inc-test.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	syncenv.AssertSessionMessageCount(t, env.DB, "inc-test", 1)
	assertMessageRoles(t, env.DB, "inc-test", "user")
	msgs := syncenv.FetchMessages(t, env.DB, "inc-test")
	require.Equal(t, "inc-test", msgs[0].SessionID, "msgs[0].SessionID = %q, want inc-test", msgs[0].SessionID)

	// Verify metadata is set from full parse.
	full, err := env.DB.GetSessionFull(
		t.Context(), "inc-test",
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, full.FileHash, "file_hash not set after full parse")
	require.NotEmpty(t, *full.FileHash, "file_hash not set after full parse")
	origHash := *full.FileHash

	// Append an assistant response.
	appendedJSON, err := json.Marshal(map[string]any{
		"type":      "assistant",
		"timestamp": tsZeroS5,
		"message": map[string]any{
			"model": "claude-sonnet-4-20250514",
			"usage": map[string]any{
				"input_tokens":                100,
				"cache_creation_input_tokens": 200,
				"cache_read_input_tokens":     200,
				"output_tokens":               200,
			},
			"content": []map[string]any{
				{"type": "text", "text": "world"},
			},
		},
	})
	require.NoError(t, err, "marshal assistant fixture")
	appended := string(appendedJSON) + "\n"
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	f.Close()
	require.NoError(t, err, "append")

	// SyncPaths triggers incremental parse.
	env.Engine.SyncPaths([]string{path})

	// Session count updated.
	syncenv.AssertSessionMessageCount(t, env.DB, "inc-test", 2)
	assertMessageRoles(
		t, env.DB, "inc-test", "user", "assistant",
	)

	// New message has correct session_id.
	msgs = syncenv.FetchMessages(t, env.DB, "inc-test")
	for i, m := range msgs {
		assert.Equal(t, "inc-test", m.SessionID, "msgs[%d].SessionID = %q, want inc-test", i, m.SessionID)
	}

	// file_hash is refreshed to the appended content's fingerprint (not
	// cleared, not left on the pre-append snapshot) so the freshness gate can
	// use it to detect a later same-size in-place rewrite.
	updated, err := env.DB.GetSessionFull(
		t.Context(), "inc-test",
	)
	require.NoError(t, err, "GetSessionFull after incremental")
	require.NotNil(t, updated.FileHash, "file_hash = nil, want appended-content hash")
	require.NotEmpty(t, *updated.FileHash, "file_hash empty after incremental append")
	assert.NotEqual(t, origHash, *updated.FileHash,
		"file_hash = %q, want it refreshed away from the pre-append snapshot", origHash)
	wantHash, err := sourcefile.ComputeFileHash(path)
	require.NoError(t, err, "hash appended file")
	assert.Equal(t, wantHash, *updated.FileHash,
		"file_hash does not match the appended file content")
	assert.True(t, updated.HasTotalOutputTokens, "HasTotalOutputTokens = false, want true")
	assert.True(t, updated.HasPeakContextTokens, "HasPeakContextTokens = false, want true")
	assert.Equal(t, 200, updated.TotalOutputTokens, "TotalOutputTokens = %d, want 200", updated.TotalOutputTokens)
	assert.Equal(t, 500, updated.PeakContextTokens, "PeakContextTokens = %d, want 500", updated.PeakContextTokens)
	assert.True(t, msgs[1].HasContextTokens, "assistant HasContextTokens = false, want true")
	assert.True(t, msgs[1].HasOutputTokens, "assistant HasOutputTokens = false, want true")
	assert.Equal(t, 200, msgs[1].OutputTokens, "assistant OutputTokens = %d, want 200", msgs[1].OutputTokens)
	assert.Equal(t, 500, msgs[1].ContextTokens, "assistant ContextTokens = %d, want 500", msgs[1].ContextTokens)
}

func TestIncrementalSync_ClaudeAgentSettingAppendUsesFullParse(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("hello", syncenv.TsZero),
	)
	path := env.WriteClaudeSession(
		t, "proj", "identity-append.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	syncenv.AssertSessionState(t, env.DB, "identity-append", func(sess *db.Session) {
		assert.Equal(t, string(parser.AgentClaude), sess.Agent)
		assert.Empty(t, sess.AgentLabel)
		assert.Empty(t, sess.Entrypoint)
	})

	appended := `{"type":"user","timestamp":"2026-06-01T00:00:02Z","uuid":"u2","parentUuid":"u1","agentSetting":"triage","entrypoint":"sdk-cli","message":{"content":"late identity"}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append")
	require.NoError(t, f.Close(), "close append")

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionMessageCount(t, env.DB, "identity-append", 2)
	syncenv.AssertSessionState(t, env.DB, "identity-append", func(sess *db.Session) {
		assert.Equal(t, string(parser.AgentClaude), sess.Agent)
		assert.Equal(t, "triage", sess.AgentLabel)
		assert.Equal(t, "sdk-cli", sess.Entrypoint)
	})
}

func TestIncrementalSync_ClaudeStoredEntrypointAppendStaysIncremental(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Real Claude CLI transcripts carry a top-level entrypoint ("cli") on
	// most message lines; the first full parse stores it as session
	// identity.
	initial := `{"type":"user","timestamp":"2026-06-01T00:00:00Z","uuid":"u1","entrypoint":"cli","message":{"content":"hello"}}` + "\n"
	path := env.WriteClaudeSession(
		t, "proj", "identity-stored.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	syncenv.AssertSessionState(t, env.DB, "identity-stored", func(sess *db.Session) {
		assert.Equal(t, "cli", sess.Entrypoint)
		assert.Equal(t, 0, sess.ParserMalformedLines)
	})

	// The appended batch repeats the already-stored entrypoint and adds a
	// malformed line. The incremental reader skips malformed lines without
	// recounting them, while a full-parse escalation re-derives
	// parser_malformed_lines for the whole file and would store 1. The
	// count staying 0 proves the append stayed on the incremental path.
	appended := "not json\n" +
		`{"type":"user","timestamp":"2026-06-01T00:00:02Z","uuid":"u2","parentUuid":"u1","entrypoint":"cli","message":{"content":"routine append"}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append")
	require.NoError(t, f.Close(), "close append")

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionMessageCount(t, env.DB, "identity-stored", 2)
	syncenv.AssertSessionState(t, env.DB, "identity-stored", func(sess *db.Session) {
		assert.Equal(t, "cli", sess.Entrypoint)
		assert.Empty(t, sess.AgentLabel)
		assert.Equal(t, 0, sess.ParserMalformedLines,
			"append with already-stored identity must stay incremental")
	})
}

func TestIncrementalSync_ClaudeAITitleAppendPersistsSessionName(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("First question", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("First answer", syncenv.TsZeroS1),
	)
	path := env.WriteClaudeSession(t, "proj", "ai-title-append.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	before, err := env.DB.GetSessionFull(t.Context(), "ai-title-append")
	require.NoError(t, err)
	require.NotNil(t, before)
	assert.Nil(t, before.SessionName)
	beforeMessages := syncenv.FetchMessages(t, env.DB, "ai-title-append")
	require.Len(t, beforeMessages, 2)

	appendFile, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = appendFile.WriteString(
		`{"type":"ai-title","aiTitle":"Generated title"}` + "\n",
	)
	require.NoError(t, err)
	require.NoError(t, appendFile.Close())
	env.Engine.SyncPaths([]string{path})

	after, err := env.DB.GetSessionFull(t.Context(), "ai-title-append")
	require.NoError(t, err)
	require.NotNil(t, after)
	name := "<nil>"
	if after.SessionName != nil {
		name = *after.SessionName
	}
	t.Logf("SessionName=%q message_count=%d", name, after.MessageCount)
	assert.Equal(t, "Generated title", name)
	assert.Equal(t, before.MessageCount, after.MessageCount)
	assert.Equal(t, 2, after.MessageCount)
	syncenv.AssertSessionState(t, env.DB, "ai-title-append", func(sess *db.Session) {
		assert.Equal(t, 2, sess.MessageCount)
	})
	afterMessages := syncenv.FetchMessages(t, env.DB, "ai-title-append")
	require.Len(t, afterMessages, len(beforeMessages))
	assert.Equal(t, beforeMessages[0].Content, afterMessages[0].Content)
}

func TestIncrementalSync_ClaudeCustomTitleAppendReplacesSessionName(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("First question", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("First answer", syncenv.TsZeroS1),
		`{"type":"ai-title","aiTitle":"Generated title"}`,
	)
	path := env.WriteClaudeSession(t, "proj", "custom-title-append.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	before, err := env.DB.GetSessionFull(t.Context(), "custom-title-append")
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.SessionName)
	assert.Equal(t, "Generated title", *before.SessionName)

	appendFile, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = appendFile.WriteString(
		`{"type":"custom-title","customTitle":"Renamed","sessionId":"custom-title-append"}` + "\n",
	)
	require.NoError(t, err)
	require.NoError(t, appendFile.Close())
	env.Engine.SyncPaths([]string{path})

	after, err := env.DB.GetSessionFull(t.Context(), "custom-title-append")
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.SessionName)
	assert.Equal(t, "Renamed", *after.SessionName)
	assert.Equal(t, 2, after.MessageCount)
}

func TestIncrementalSync_ClaudeAITitleAndMessageAppendPersistsSessionName(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("First question", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("First answer", syncenv.TsZeroS1),
	)
	path := env.WriteClaudeSession(t, "proj", "ai-title-message.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	appended := testjsonl.JoinJSONL(
		`{"type":"ai-title","aiTitle":"Generated title"}`,
		testjsonl.ClaudeUserJSON("Second question", tsZeroS5),
	)
	appendFile, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = appendFile.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, appendFile.Close())
	env.Engine.SyncPaths([]string{path})

	stored, err := env.DB.GetSessionFull(t.Context(), "ai-title-message")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NotNil(t, stored.SessionName)
	assert.Equal(t, "Generated title", *stored.SessionName)
	assert.Equal(t, 3, stored.MessageCount)
	syncenv.AssertSessionState(t, env.DB, "ai-title-message", func(sess *db.Session) {
		assert.Equal(t, 3, sess.MessageCount)
	})
	messages := syncenv.FetchMessages(t, env.DB, "ai-title-message")
	require.Len(t, messages, 3)
	assert.Equal(t, "Second question", messages[2].Content)
	t.Logf("SessionName=%q message_count=%d new_message=%q", *stored.SessionName, stored.MessageCount, messages[2].Content)
}

func TestIncrementalSync_ClaudeStoredAITitleAppendStaysIncremental(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("First question", syncenv.TsZero),
		`{"type":"ai-title","aiTitle":"Stored title"}`,
		testjsonl.ClaudeAssistantJSON("First answer", syncenv.TsZeroS1),
	)
	path := env.WriteClaudeSession(t, "proj", "stored-ai-title.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	appended := "not json\n" +
		`{"type":"ai-title","aiTitle":"Stored title"}` + "\n"
	appendFile, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = appendFile.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, appendFile.Close())
	env.Engine.SyncPaths([]string{path})

	stored, err := env.DB.GetSessionFull(t.Context(), "stored-ai-title")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.NotNil(t, stored.SessionName)
	assert.Equal(t, "Stored title", *stored.SessionName)
	assert.Equal(t, 0, stored.ParserMalformedLines)
	assert.True(t, stored.LastWriteIncremental)
	syncenv.AssertSessionState(t, env.DB, "stored-ai-title", func(sess *db.Session) {
		assert.Equal(t, 0, sess.ParserMalformedLines)
	})
	t.Logf("ParserMalformedLines=%d SessionName=%q LastWriteIncremental=%t", stored.ParserMalformedLines, *stored.SessionName, stored.LastWriteIncremental)
}

func TestIncrementalSync_ClaudeClearedRenameAITitleAppendKeepsNameEmpty(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("First question", syncenv.TsZero),
		`{"type":"ai-title","aiTitle":"Generated title"}`,
		`{"type":"system","content":"<command-name>/rename</command-name><command-args></command-args>"}`,
		testjsonl.ClaudeAssistantJSON("First answer", syncenv.TsZeroS1),
	)
	path := env.WriteClaudeSession(t, "proj", "cleared-rename.jsonl", initial)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	appendTitle := func() {
		t.Helper()
		appendFile, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = appendFile.WriteString(
			"not json\n" +
				`{"type":"ai-title","aiTitle":"Generated title"}` + "\n",
		)
		require.NoError(t, err)
		require.NoError(t, appendFile.Close())
		env.Engine.SyncPaths([]string{path})
	}

	appendTitle()
	first, err := env.DB.GetSessionFull(t.Context(), "cleared-rename")
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Nil(t, first.SessionName)
	assert.Equal(t, 1, first.ParserMalformedLines)
	appendTitle()
	second, err := env.DB.GetSessionFull(t.Context(), "cleared-rename")
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.Nil(t, second.SessionName)
	assert.Equal(t, 2, second.ParserMalformedLines)
	syncenv.AssertSessionState(t, env.DB, "cleared-rename", func(sess *db.Session) {
		assert.Equal(t, 2, sess.ParserMalformedLines)
	})
	t.Logf("SessionName=%q ParserMalformedLines=%d then %d", "", first.ParserMalformedLines, second.ParserMalformedLines)
}

func TestIncrementalSync_ClaudeOrdinalDriftRebuildsSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	initial := testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("message 0", syncenv.TsZero), testjsonl.ClaudeUserJSON("message 1", tsZeroS5))
	path := env.WriteClaudeSession(t, "proj", "drift.jsonl", initial)
	require.Zero(t, env.Engine.SyncAll(ctx, nil).Failed)
	conn, err := sql.Open("agentsview_archive_sqlite3", env.DB.Path())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(ctx, "DELETE FROM messages WHERE session_id = ?", "drift")
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "UPDATE sessions SET message_count = 0, next_ordinal = 0 WHERE id = ?", "drift")
	require.NoError(t, err)
	require.NoError(t, env.DB.InsertMessages(ctx, []db.Message{{SessionID: "drift", Ordinal: 0, Role: "user", Content: "stray 0"}}))
	before, err := env.DB.GetSessionFull(ctx, "drift")
	require.NoError(t, err)
	messages := syncenv.FetchMessages(t, env.DB, "drift")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.ClaudeUserJSON("message 2", tsZeroS5) + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, err = conn.ExecContext(ctx, `CREATE TRIGGER fail_drift_insert BEFORE INSERT ON messages
		WHEN NEW.session_id = 'drift' BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	require.NoError(t, err)
	require.Equal(t, 1, env.Engine.SyncAll(ctx, nil).Failed)
	after, err := env.DB.GetSessionFull(ctx, "drift")
	require.NoError(t, err)
	assert.Equal(t, messages, syncenv.FetchMessages(t, env.DB, "drift"))
	assert.Equal(t, before.NextOrdinal, after.NextOrdinal)
	_, err = conn.ExecContext(ctx, `DROP TRIGGER fail_drift_insert`)
	require.NoError(t, err)
	require.Zero(t, env.Engine.SyncAll(ctx, nil).Failed)
	msgs := syncenv.FetchMessages(t, env.DB, "drift")
	require.Len(t, msgs, 3)
	for i, msg := range msgs {
		assert.Equal(t, i, msg.Ordinal)
		assert.Equal(t, fmt.Sprintf("message %d", i), msg.Content)
	}
	stored, err := env.DB.GetSessionFull(ctx, "drift")
	require.NoError(t, err)
	assert.Equal(t, 3, stored.NextOrdinal)
}

func TestClaudeIncrementalCausePrecedesSubagentTitleChange(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	path := env.WriteSession(t, env.ClaudeDir, filepath.Join("proj", "parent", "subagents", "agent-precedence.jsonl"), testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("answer", syncenv.TsZeroS1),
	))
	require.Zero(t, env.Engine.SyncAll(t.Context(), nil).Failed)
	require.NoError(t, env.DB.InsertMessages(t.Context(), []db.Message{{SessionID: "agent-precedence", Ordinal: 2, Role: "user", Content: "stray"}}))
	require.NoError(t, os.WriteFile(strings.TrimSuffix(path, ".jsonl")+".meta.json", []byte(`{"description":"Updated task"}`), 0o644))
	appendClaudeSplitLines(t, path, testjsonl.ClaudeUserJSON("continued", tsZeroS5))
	logs := testutil.CaptureLog(t)
	env.Engine.SyncPaths([]string{path})
	assert.Contains(t, logs.String(), "full parse claude "+path+": stored ordinals drifted")
	assert.NotContains(t, logs.String(), "full parse claude "+path+": subagent title changed")
}

func TestClaudeOrdinalDriftKeepsAmbiguousPinnedNote(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	path := env.WriteSession(t, env.ClaudeDir, filepath.Join("proj", "parent", "subagents", "agent-drift-pin.jsonl"), testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("duplicate", syncenv.TsZero),
		testjsonl.ClaudeUserJSON("duplicate", syncenv.TsZero),
	))
	require.Zero(t, env.Engine.SyncAll(ctx, nil).Failed)
	require.NoError(t, env.DB.InsertMessages(ctx, []db.Message{
		{SessionID: "agent-drift-pin", Ordinal: 2, Role: "user", Content: "duplicate", Timestamp: syncenv.TsZero},
		{SessionID: "agent-drift-pin", Ordinal: 3, Role: "user", Content: "duplicate", Timestamp: syncenv.TsZero},
	}))
	old := syncenv.FetchMessages(t, env.DB, "agent-drift-pin")
	_, err := env.DB.PinMessage(ctx, "agent-drift-pin", old[3].ID, new("keep this note"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(strings.TrimSuffix(path, ".jsonl")+".meta.json", []byte(`{"description":"Updated task"}`), 0o644))
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.ClaudeUserJSON("new message", tsZeroS5) + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	conn, err := sql.Open("sqlite3", env.DB.Path())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, conn.Close()) })
	_, err = conn.ExecContext(ctx, `CREATE TRIGGER fail_copy BEFORE INSERT ON messages
		WHEN NEW.session_id LIKE 'agent-drift-pin:replaced:%' BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	require.NoError(t, err)
	require.Equal(t, 1, env.Engine.SyncAll(ctx, nil).Failed)
	assert.Equal(t, old, syncenv.FetchMessages(t, env.DB, "agent-drift-pin"))
	_, err = conn.ExecContext(ctx, `DROP TRIGGER fail_copy`)
	require.NoError(t, err)
	require.Zero(t, env.Engine.SyncAll(ctx, nil).Failed)
	assert.Len(t, syncenv.FetchMessages(t, env.DB, "agent-drift-pin"), 3)
	pins, err := env.DB.ListPinnedMessages(ctx, "agent-drift-pin", "")
	require.NoError(t, err)
	assert.Empty(t, pins)
	trashed, err := env.DB.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 1)
	pins, err = env.DB.ListPinnedMessages(ctx, trashed[0].ID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, 3, pins[0].Ordinal)
	require.NotNil(t, pins[0].Note)
	assert.Equal(t, "keep this note", *pins[0].Note)
}

func TestClaudeOrdinalDriftFailedReplacementRetries(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"sync", "first import", "single session"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			env := syncenv.SetupAgent(t, parser.AgentClaude)
			path := env.WriteClaudeSession(t, "proj", "drift-retry.jsonl", testjsonl.JoinJSONL(
				testjsonl.ClaudeUserJSON("message 0", syncenv.TsZero),
				testjsonl.ClaudeUserJSON("message 1", tsZeroS5),
			))
			require.Equal(t, 0, env.Engine.SyncAll(ctx, nil).Failed)
			require.NoError(t, env.DB.InsertMessages(ctx, []db.Message{{SessionID: "drift-retry", Ordinal: 2, Role: "user", Content: "stray"}}))
			if mode == "first import" {
				require.NoError(t, env.DB.SetSessionDataVersion(ctx, "drift-retry", db.CurrentDataVersion()-1))
				env.Engine = sync.NewEngine(ctx, env.DB, sync.EngineConfig{
					AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {env.ClaudeDir}},
					Machine:   "local",
				})
				t.Cleanup(env.Engine.Close)
			}
			appendMessage := func(content string) {
				t.Helper()
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
				require.NoError(t, err)
				_, err = f.WriteString(testjsonl.ClaudeUserJSON(content, tsZeroS5) + "\n")
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
			appendMessage("message 2")
			before, err := env.DB.GetSessionFull(ctx, "drift-retry")
			require.NoError(t, err)
			messages := syncenv.FetchMessages(t, env.DB, "drift-retry")
			version := env.DB.GetSessionDataVersion(ctx, "drift-retry")
			conn, err := sql.Open("sqlite3", env.DB.Path())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, conn.Close()) })
			_, err = conn.ExecContext(ctx, `CREATE TRIGGER fail_drift_insert BEFORE INSERT ON messages
				WHEN NEW.session_id = 'drift-retry' BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
			require.NoError(t, err)
			switch mode {
			case "sync":
				require.Equal(t, 1, env.Engine.SyncAll(ctx, nil).Failed)
			case "first import":
				stats, ran, err := env.Engine.RunFirstImport(ctx, nil)
				require.NoError(t, err)
				require.True(t, ran)
				require.Equal(t, 1, stats.Failed)
			case "single session":
				require.Error(t, env.Engine.SyncSingleSessionContext(ctx, "drift-retry"))
			}
			after, err := env.DB.GetSessionFull(ctx, "drift-retry")
			require.NoError(t, err)
			assert.Equal(t, messages, syncenv.FetchMessages(t, env.DB, "drift-retry"))
			assert.Equal(t, before.NextOrdinal, after.NextOrdinal)
			assert.Equal(t, before.FileSize, after.FileSize)
			assert.Equal(t, version, env.DB.GetSessionDataVersion(ctx, "drift-retry"))
			_, err = conn.ExecContext(ctx, `DROP TRIGGER fail_drift_insert`)
			require.NoError(t, err)
			switch mode {
			case "first import":
				_, _, err = env.Engine.RunFirstImport(ctx, nil)
				require.NoError(t, err)
			case "single session":
				require.NoError(t, env.Engine.SyncSingleSessionContext(ctx, "drift-retry"))
			default:
				require.Equal(t, 0, env.Engine.SyncAll(ctx, nil).Failed)
			}
			appendMessage("message 3")
			require.Equal(t, 0, env.Engine.SyncAll(ctx, nil).Failed)
			stored, err := env.DB.GetSessionFull(ctx, "drift-retry")
			require.NoError(t, err)
			assert.True(t, stored.LastWriteIncremental)
			got := syncenv.FetchMessages(t, env.DB, "drift-retry")
			require.Len(t, got, 4)
			for i, msg := range got {
				assert.Equal(t, i, msg.Ordinal)
				assert.Equal(t, fmt.Sprintf("message %d", i), msg.Content)
			}
		})
	}
}

func TestIncrementalSync_ClaudeFilteredTailAdvancesNextOrdinal(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
	)
	path := env.WriteClaudeSession(
		t, "proj", "filtered-tail.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	firstAppend := testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_pair","name":"Read","input":{"file_path":"README.md"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"r1","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_pair","content":"ok"}]}}`,
	) + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open first append")
	_, err = f.WriteString(firstAppend)
	require.NoError(t, err, "write first append")
	require.NoError(t, f.Close())

	env.Engine.SyncPaths([]string{path})

	secondAppend := testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2024-01-01T10:00:03Z","uuid":"a2","parentUuid":"r1","message":{"content":[{"type":"text","text":"done"}],"usage":{"input_tokens":1,"output_tokens":2},"stop_reason":"end_turn"}}`,
	) + "\n"
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open second append")
	_, err = f.WriteString(secondAppend)
	require.NoError(t, err, "write second append")
	require.NoError(t, f.Close())

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "filtered-tail")
	require.Len(t, msgs, 3)
	assert.Equal(t, 0, msgs[0].Ordinal, "ordinal 0")
	assert.Equal(t, 1, msgs[1].Ordinal, "ordinal 1")
	assert.Equal(t, 3, msgs[2].Ordinal, "ordinal 2")
}

func TestIncrementalSync_ClaudeQueueOperationPreservesSubagentMapping(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
	)
	path := env.WriteClaudeSession(
		t, "proj", "queued-subagent.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appended := testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_queue","name":"Agent","input":{"description":"inspect","subagent_type":"Explore","prompt":"inspect"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
		`{"type":"queue-operation","operation":"enqueue","timestamp":"2024-01-01T10:00:02Z","sessionId":"queued-subagent","content":"{\"task_id\":\"childqueue\",\"tool_use_id\":\"toolu_queue\",\"description\":\"inspect\",\"task_type\":\"local_agent\"}"}`,
	) + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append queue mapping")
	require.NoError(t, f.Close())

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "queued-subagent")
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(
		t,
		"agent-childqueue",
		msgs[1].ToolCalls[0].SubagentSessionID,
		"subagent_session_id",
	)
}

func TestIncrementalSync_ClaudeQueueOperationOnlyRepairsStoredSubagentMapping(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_queue_only","name":"Agent","input":{"description":"inspect","subagent_type":"Explore","prompt":"inspect"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
	)
	path := env.WriteClaudeSession(
		t, "proj", "queued-subagent-split.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appended := testjsonl.JoinJSONL(
		`{"type":"queue-operation","operation":"enqueue","timestamp":"2024-01-01T10:00:02Z","sessionId":"queued-subagent-split","content":"{\"task_id\":\"childqueueonly\",\"tool_use_id\":\"toolu_queue_only\",\"description\":\"inspect\",\"task_type\":\"local_agent\"}"}`,
	) + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append queue mapping")
	require.NoError(t, f.Close())

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "queued-subagent-split")
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(
		t,
		"agent-childqueueonly",
		msgs[1].ToolCalls[0].SubagentSessionID,
		"subagent_session_id",
	)
}

func TestIncrementalSync_ClaudeProgressOnlyRepairsStoredSubagentMapping(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_progress_only","name":"Agent","input":{"description":"inspect","subagent_type":"Explore","prompt":"inspect"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
	)
	path := env.WriteClaudeSession(
		t, "proj", "progress-subagent-split.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appended := testjsonl.JoinJSONL(
		`{"type":"progress","timestamp":"2024-01-01T10:00:02Z","parentToolUseID":"toolu_progress_only","data":{"type":"agent_progress","agentId":"childprogressonly"}}`,
	) + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append progress mapping")
	require.NoError(t, f.Close())

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "progress-subagent-split")
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(
		t,
		"agent-childprogressonly",
		msgs[1].ToolCalls[0].SubagentSessionID,
		"subagent_session_id",
	)
}

func TestIncrementalSync_ClaudeProgressWithLateResultPersistsBoth(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_progress_late","name":"Agent","input":{"description":"inspect","subagent_type":"Explore","prompt":"inspect"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
	)
	path := env.WriteClaudeSession(
		t, "proj", "progress-late-result.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appended := testjsonl.JoinJSONL(
		`{"type":"progress","timestamp":"2024-01-01T10:00:02Z","parentToolUseID":"toolu_progress_late","data":{"type":"agent_progress","agentId":"childlate"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:03Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_progress_late","content":"inspected"}]}}`,
	) + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append progress mapping and result")
	require.NoError(t, f.Close())

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "progress-late-result")
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t,
		"agent-childlate", msgs[1].ToolCalls[0].SubagentSessionID,
		"subagent_session_id",
	)
	assert.Equal(t,
		"inspected", msgs[1].ToolCalls[0].ResultContent,
		"result_content",
	)
}

// TestIncrementalSync_ClaudeFileReplaced verifies that when a
// session file is replaced atomically (new inode/device), the
// sync engine detects the identity change and falls back to a
// full parse instead of treating the new content as an append.
func TestIncrementalSync_ClaudeFileReplaced(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	original := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsZero),
	)
	path := env.WriteClaudeSession(
		t, "proj", "replaced.jsonl", original,
	)
	env.Engine.SyncAll(t.Context(), nil)

	syncenv.AssertSessionMessageCount(t, env.DB, "replaced", 1)

	full, err := env.DB.GetSessionFull(
		t.Context(), "replaced",
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, full.FileInode, "file_inode not populated after initial sync")
	require.NotZero(t, *full.FileInode, "file_inode not populated after initial sync")
	origInode := *full.FileInode

	// Atomically replace the file. The content is longer than the
	// original so an incremental parse would mistakenly append the
	// new file's bytes past the old offset.
	replacement := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("second", syncenv.TsZero),
		testjsonl.ClaudeUserJSON("third", tsZeroS5),
	)
	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(replacement), 0o644), "write replacement")
	require.NoError(t, os.Rename(tmp, path), "rename replacement")

	env.Engine.SyncPaths([]string{path})

	// The stored inode must track the new file (i.e. a full
	// parse re-ran and overwrote the identity). If the incremental
	// path had run instead, the old inode would still be stored
	// and the appended bytes would be interpreted as continuation
	// of the original file.
	full, err = env.DB.GetSessionFull(
		t.Context(), "replaced",
	)
	require.NoError(t, err, "GetSessionFull after replace")
	require.NotNil(t, full.FileInode, "file_inode cleared after replace")
	assert.NotEqual(t, origInode, *full.FileInode, "file_inode = %d, want change from original", *full.FileInode)
	// File size in the DB should match the replacement, not the
	// pre-replacement size that an incremental parse would have
	// left in place.
	newInfo, err := os.Stat(path)
	require.NoError(t, err, "stat replacement")
	require.NotNil(t, full.FileSize, "file_size = nil, want %d (full-parse size)", newInfo.Size())
	assert.Equal(t, newInfo.Size(), *full.FileSize, "file_size = %v, want %d (full-parse size)", *full.FileSize, newInfo.Size())
}

func TestIncrementalSync_ClaudeTruncatedFileReplacesStoredMessages(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	original := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("stale assistant", tsZeroS5),
	)
	path := env.WriteClaudeSession(
		t, "proj", "truncated-replace.jsonl", original,
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "truncated-replace", 2)

	replacement := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("replacement", syncenv.TsZero),
	)
	require.Less(t, len(replacement), len(original), "replacement must truncate file")
	require.NoError(t, os.WriteFile(path, []byte(replacement), 0o644), "write truncated replacement")

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionMessageCount(t, env.DB, "truncated-replace", 1)
	msgs := syncenv.FetchMessages(t, env.DB, "truncated-replace")
	require.Len(t, msgs, 1)
	assert.Equal(t, "replacement", msgs[0].Content)
}

func TestIncrementalSync_ClaudeSameSizeFileReplaceUsesFullParse(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	original := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("alpha", tsZeroS5),
	)
	path := env.WriteClaudeSession(
		t, "proj", "same-size-replace.jsonl", original,
	)
	env.Engine.SyncAll(t.Context(), nil)

	replacement := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("third", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("bravo", tsZeroS5),
	)
	require.Len(t, replacement, len(original), "replacement fixture must keep same byte size")
	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(replacement), 0o644), "write replacement")
	require.NoError(t, os.Rename(tmp, path), "rename replacement")

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "same-size-replace")
	require.Len(t, msgs, 2)
	assert.Equal(t, "third", msgs[0].Content)
	assert.Equal(t, "bravo", msgs[1].Content)
}

func TestIncrementalSync_ClaudeSameSizeSameMtimeFileReplaceUsesFullParse(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	original := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("alpha", tsZeroS5),
	)
	path := env.WriteClaudeSession(
		t, "proj", "same-size-same-mtime-replace.jsonl", original,
	)
	env.Engine.SyncAll(t.Context(), nil)

	full, err := env.DB.GetSessionFull(
		t.Context(), "same-size-same-mtime-replace",
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, full.FileInode, "file_inode not populated after initial sync")
	origInode := *full.FileInode
	info, err := os.Stat(path)
	require.NoError(t, err, "stat original")
	originalMtime := info.ModTime()

	replacement := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("third", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("bravo", tsZeroS5),
	)
	require.Len(t, replacement, len(original), "replacement fixture must keep same byte size")
	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(replacement), 0o644), "write replacement")
	require.NoError(t, os.Rename(tmp, path), "rename replacement")
	require.NoError(t, os.Chtimes(path, originalMtime, originalMtime), "restore replacement mtime")

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "same-size-same-mtime-replace")
	require.Len(t, msgs, 2)
	assert.Equal(t, "third", msgs[0].Content)
	assert.Equal(t, "bravo", msgs[1].Content)
	full, err = env.DB.GetSessionFull(
		t.Context(), "same-size-same-mtime-replace",
	)
	require.NoError(t, err, "GetSessionFull after replace")
	require.NotNil(t, full.FileInode, "file_inode cleared after replace")
	assert.NotEqual(t, origInode, *full.FileInode)
}

func TestIncrementalSync_ClaudeForkSameSizeSameMtimeFileReplaceUsesFullParse(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	original := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "start", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "ok", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "step2", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "ok2", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:00:04Z", "step3", "e", "d").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:05Z", "ok3", "f", "e").
		AddClaudeUserWithUUID("2024-01-01T10:00:06Z", "step4", "g", "f").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:07Z", "ok4", "h", "g").
		AddClaudeUserWithUUID("2024-01-01T10:00:08Z", "step5", "k", "h").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:09Z", "ok5", "l", "k").
		AddClaudeUserWithUUID("2024-01-01T10:01:00Z", "fork-start", "i", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:01Z", "fork-ok", "j", "i").
		String()
	path := env.WriteClaudeSession(
		t, "proj", "same-size-same-mtime-fork-replace.jsonl", original,
	)
	env.Engine.SyncAll(t.Context(), nil)

	syncenv.AssertSessionMessageCount(t, env.DB, "same-size-same-mtime-fork-replace", 10)
	syncenv.AssertSessionMessageCount(t, env.DB, "same-size-same-mtime-fork-replace-i", 2)
	full, err := env.DB.GetSessionFull(
		t.Context(), "same-size-same-mtime-fork-replace",
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, full.FileInode, "file_inode not populated after initial sync")
	origInode := *full.FileInode
	info, err := os.Stat(path)
	require.NoError(t, err, "stat original")
	originalMtime := info.ModTime()

	replacement := testjsonl.NewSessionBuilder().
		AddClaudeUserWithUUID("2024-01-01T10:00:00Z", "START", "a", "").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:01Z", "no", "b", "a").
		AddClaudeUserWithUUID("2024-01-01T10:00:02Z", "STEP2", "c", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:03Z", "NO2", "d", "c").
		AddClaudeUserWithUUID("2024-01-01T10:00:04Z", "STEP3", "e", "d").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:05Z", "NO3", "f", "e").
		AddClaudeUserWithUUID("2024-01-01T10:00:06Z", "STEP4", "g", "f").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:07Z", "NO4", "h", "g").
		AddClaudeUserWithUUID("2024-01-01T10:00:08Z", "STEP5", "k", "h").
		AddClaudeAssistantWithUUID("2024-01-01T10:00:09Z", "NO5", "l", "k").
		AddClaudeUserWithUUID("2024-01-01T10:01:00Z", "fork-other", "i", "b").
		AddClaudeAssistantWithUUID("2024-01-01T10:01:01Z", "FORK-NO", "j", "i").
		String()
	require.Len(t, replacement, len(original), "replacement fixture must keep same byte size")
	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, []byte(replacement), 0o644), "write replacement")
	require.NoError(t, os.Rename(tmp, path), "rename replacement")
	require.NoError(t, os.Chtimes(path, originalMtime, originalMtime), "restore replacement mtime")

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "same-size-same-mtime-fork-replace")
	require.Len(t, msgs, 10)
	assert.Equal(t, "START", msgs[0].Content)
	assert.Equal(t, "NO5", msgs[9].Content)
	forkMsgs := syncenv.FetchMessages(t, env.DB, "same-size-same-mtime-fork-replace-i")
	require.Len(t, forkMsgs, 2)
	assert.Equal(t, "fork-other", forkMsgs[0].Content)
	assert.Equal(t, "FORK-NO", forkMsgs[1].Content)
	full, err = env.DB.GetSessionFull(
		t.Context(), "same-size-same-mtime-fork-replace",
	)
	require.NoError(t, err, "GetSessionFull after replace")
	require.NotNil(t, full.FileInode, "file_inode cleared after replace")
	assert.NotEqual(t, origInode, *full.FileInode)
}

func TestIncrementalSync_ClaudePathRewriterIgnoresTempInodeChange(t *testing.T) {
	t.Parallel()
	db := dbtest.OpenTestDB(t)
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	const remoteRoot = "/home/test/.claude/projects"
	rewriter := func(p string) string {
		for _, root := range []string{firstRoot, secondRoot} {
			rel, err := filepath.Rel(root, p)
			if err == nil && !strings.HasPrefix(rel, "..") {
				return "host:" + filepath.ToSlash(
					filepath.Join(remoteRoot, rel),
				)
			}
		}
		return "host:" + filepath.ToSlash(p)
	}
	content := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("alpha", tsZeroS5),
	)
	firstPath := filepath.Join(firstRoot, "proj", "remote-same.jsonl")
	dbtest.WriteTestFile(t, firstPath, []byte(content))
	firstInfo, err := os.Stat(firstPath)
	require.NoError(t, err, "stat first temp copy")
	firstEngine := sync.NewEngine(t.Context(), db, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {firstRoot},
		},
		Machine:      "host",
		IDPrefix:     "host~",
		PathRewriter: rewriter,
		Ephemeral:    true,
	})
	syncenv.RunSyncAndAssert(t, firstEngine, sync.SyncStats{
		TotalSessions: 1, Synced: 1,
	})

	secondPath := filepath.Join(secondRoot, "proj", "remote-same.jsonl")
	dbtest.WriteTestFile(t, secondPath, []byte(content))
	require.NoError(t,
		os.Chtimes(secondPath, firstInfo.ModTime(), firstInfo.ModTime()),
		"preserve remote mtime on second temp copy",
	)
	secondEngine := sync.NewEngine(t.Context(), db, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {secondRoot},
		},
		Machine:      "host",
		IDPrefix:     "host~",
		PathRewriter: rewriter,
		Ephemeral:    true,
	})
	syncenv.RunSyncAndAssert(t, secondEngine, sync.SyncStats{
		TotalSessions: 1, Synced: 0, Skipped: 1,
	})
}

// TestIncrementalSync_ClaudePathRewriterSameSizeSameMtimeRewrite covers the
// remote (path-rewritten) equivalent of the same-size, same-mtime in-place
// rewrite. A remote re-download always lands on a fresh inode, so the inode net
// is disabled for path-rewritten sources; only the content hash can tell an
// unchanged re-download from a rewrite that kept the same size and mtime. The
// content guard hashes the materialized download, so an unchanged copy must
// still skip while a genuine same-size same-mtime rewrite must full-parse.
func TestIncrementalSync_ClaudePathRewriterSameSizeSameMtimeRewrite(t *testing.T) {
	original := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("alpha", tsZeroS5),
	)
	changed := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("third", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("bravo", tsZeroS5),
	)
	require.Len(t, changed, len(original), "fixtures must keep same byte size")

	const remoteRoot = "/home/test/.claude/projects"
	mkRewriter := func(roots ...string) func(string) string {
		return func(p string) string {
			for _, root := range roots {
				rel, err := filepath.Rel(root, p)
				if err == nil && !strings.HasPrefix(rel, "..") {
					return "host:" + filepath.ToSlash(
						filepath.Join(remoteRoot, rel),
					)
				}
			}
			return "host:" + filepath.ToSlash(p)
		}
	}

	tests := []struct {
		name          string
		second        string
		wantSynced    int
		wantSkipped   int
		wantUser      string
		wantAssistant string
	}{
		{
			name:          "unchanged re-download skips",
			second:        original,
			wantSynced:    0,
			wantSkipped:   1,
			wantUser:      "first",
			wantAssistant: "alpha",
		},
		{
			name:          "same-size same-mtime rewrite full-parses",
			second:        changed,
			wantSynced:    1,
			wantSkipped:   0,
			wantUser:      "third",
			wantAssistant: "bravo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			database := dbtest.OpenTestDB(t)
			firstRoot := t.TempDir()
			secondRoot := t.TempDir()
			rewriter := mkRewriter(firstRoot, secondRoot)

			firstPath := filepath.Join(firstRoot, "proj", "remote-rewrite.jsonl")
			dbtest.WriteTestFile(t, firstPath, []byte(original))
			firstInfo, err := os.Stat(firstPath)
			require.NoError(t, err, "stat first temp copy")
			firstEngine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentClaude: {firstRoot},
				},
				Machine:      "host",
				IDPrefix:     "host~",
				PathRewriter: rewriter,
				Ephemeral:    true,
			})
			syncenv.RunSyncAndAssert(t, firstEngine, sync.SyncStats{
				TotalSessions: 1, Synced: 1,
			})

			// Second temp copy: same byte size, same mtime, different inode.
			// Only the content differs (or not, per the case).
			secondPath := filepath.Join(secondRoot, "proj", "remote-rewrite.jsonl")
			dbtest.WriteTestFile(t, secondPath, []byte(tt.second))
			require.NoError(t, os.Chtimes(secondPath, firstInfo.ModTime(), firstInfo.ModTime()),
				"preserve remote mtime on second temp copy",
			)
			secondEngine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
				AgentDirs: map[parser.AgentType][]string{
					parser.AgentClaude: {secondRoot},
				},
				Machine:      "host",
				IDPrefix:     "host~",
				PathRewriter: rewriter,
				Ephemeral:    true,
			})
			syncenv.RunSyncAndAssert(t, secondEngine, sync.SyncStats{
				TotalSessions: 1,
				Synced:        tt.wantSynced,
				Skipped:       tt.wantSkipped,
			})

			msgs := syncenv.FetchMessages(t, database, "host~remote-rewrite")
			require.Len(t, msgs, 2)
			assert.Equal(t, tt.wantUser, msgs[0].Content)
			assert.Equal(t, tt.wantAssistant, msgs[1].Content)
		})
	}
}

func TestIncrementalSync_ClaudeSameSizeInPlaceRewriteClearsStaleRows(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	original := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("stale assistant", tsZeroS5),
	)
	path := env.WriteClaudeSession(
		t, "proj", "same-size-in-place.jsonl", original,
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "same-size-in-place", 2)

	replacement := ""
	for padding := range 4096 {
		candidate := testjsonl.JoinJSONL(
			testjsonl.ClaudeUserJSON(
				"replacement"+strings.Repeat("x", padding),
				syncenv.TsZero,
			),
		)
		if len(candidate) == len(original) {
			replacement = candidate
			break
		}
	}
	require.NotEmpty(t, replacement, "failed to build same-size replacement fixture")
	require.Len(t, replacement, len(original), "replacement fixture must keep same byte size")

	require.NoError(t, os.WriteFile(path, []byte(replacement), 0o644), "write in-place replacement")
	now := time.Now().Add(time.Second)
	require.NoError(t, os.Chtimes(path, now, now), "bump replacement mtime")

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionMessageCount(t, env.DB, "same-size-in-place", 1)
	msgs := syncenv.FetchMessages(t, env.DB, "same-size-in-place")
	require.Len(t, msgs, 1)
	assert.Contains(t, msgs[0].Content, "replacement")
}

// TestIncrementalSync_ClaudeSameSizeSameMtimeInPlaceRewriteUsesFullParse pins
// the worst case for the stat-only fast-skip: a file rewritten in place (same
// inode and device) with the same byte size and the same mtime. Two fast
// successive writes landing in one filesystem mtime granule produce exactly
// this state in the wild, and neither the size/mtime skip nor the inode net can
// see the change. The engine must still detect the new content and full-parse
// instead of serving the stale rows.
func TestIncrementalSync_ClaudeSameSizeSameMtimeInPlaceRewriteUsesFullParse(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	original := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("alpha", tsZeroS5),
	)
	path := env.WriteClaudeSession(
		t, "proj", "same-size-same-mtime-in-place.jsonl", original,
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "same-size-same-mtime-in-place", 2)

	full, err := env.DB.GetSessionFull(
		t.Context(), "same-size-same-mtime-in-place",
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, full.FileInode, "file_inode not populated after initial sync")
	origInode := *full.FileInode
	info, err := os.Stat(path)
	require.NoError(t, err, "stat original")
	originalMtime := info.ModTime()

	replacement := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("third", syncenv.TsZero),
		testjsonl.ClaudeAssistantJSON("bravo", tsZeroS5),
	)
	require.Len(t, replacement, len(original), "replacement fixture must keep same byte size")

	// Rewrite in place so the inode/device do not change, then restore the
	// original mtime so size, mtime, inode, and device all match what the
	// initial sync stored. Only the content differs.
	require.NoError(t, os.WriteFile(path, []byte(replacement), 0o644), "in-place rewrite")
	require.NoError(t, os.Chtimes(path, originalMtime, originalMtime), "restore mtime")

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "same-size-same-mtime-in-place")
	require.Len(t, msgs, 2)
	assert.Equal(t, "third", msgs[0].Content)
	assert.Equal(t, "bravo", msgs[1].Content)

	full, err = env.DB.GetSessionFull(
		t.Context(), "same-size-same-mtime-in-place",
	)
	require.NoError(t, err, "GetSessionFull after replace")
	require.NotNil(t, full.FileInode, "file_inode cleared after replace")
	// The rewrite was in place, so the inode is unchanged: the fix must catch
	// the content change through the stored hash, not the identity net.
	assert.Equal(t, origInode, *full.FileInode)
}

// TestIncrementalSync_ClaudeMidStreamSplitFallsBackToFullParse covers
// the cross-sync split case: the first sync stores a partial assistant
// snapshot (one of several streaming snapshots) and the next sync
// appends a later snapshot of the SAME response (same message.id).
// The engine must detect the shared id and collapse both snapshots into
// one assistant message instead of two. The split path re-parses the run
// from its first record; when the run cannot be located it still falls
// back to a whole-transcript parse, which force-replaces every row.
func TestIncrementalSync_ClaudeMidStreamSplitFallsBackToFullParse(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	first, err := json.Marshal(map[string]any{
		"type":      "assistant",
		"timestamp": tsZeroS5,
		"uuid":      "a1",
		"message": map[string]any{
			"id":    "msg_split",
			"model": "claude-sonnet-4-20250514",
			"usage": map[string]any{
				"input_tokens":  10,
				"output_tokens": 1,
			},
			"content": []map[string]any{
				{"type": "text", "text": "Hello"},
			},
			"stop_reason": "tool_use",
		},
	})
	require.NoError(t, err, "marshal first snapshot")

	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("hello", syncenv.TsZero),
		string(first),
	)
	path := env.WriteClaudeSession(
		t, "proj", "split-stream.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	syncenv.AssertSessionMessageCount(t, env.DB, "split-stream", 2)

	// Append a continuation snapshot with the same message.id —
	// this is the second half of the same streaming response.
	second, err := json.Marshal(map[string]any{
		"type":       "assistant",
		"timestamp":  syncenv.TsEarly,
		"uuid":       "a2",
		"parentUuid": "a1",
		"message": map[string]any{
			"id":    "msg_split",
			"model": "claude-sonnet-4-20250514",
			"usage": map[string]any{
				"input_tokens":  10,
				"output_tokens": 2,
			},
			"content": []map[string]any{
				{"type": "text", "text": "Hello world"},
			},
			"stop_reason": "end_turn",
		},
	})
	require.NoError(t, err, "marshal second snapshot")

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(string(second) + "\n")
	f.Close()
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	// After the full-parse fallback, the two same-message.id
	// snapshots are merged into ONE assistant message — total
	// message count stays at 2 (user + merged assistant).
	syncenv.AssertSessionMessageCount(t, env.DB, "split-stream", 2)

	msgs := syncenv.FetchMessages(t, env.DB, "split-stream")
	require.Len(t, msgs, 2, "len(msgs) = %d, want 2", len(msgs))
	require.Equal(t, "assistant", msgs[1].Role, "msgs[1].Role = %q, want assistant", msgs[1].Role)
	// The partial snapshot ("Hello") must be REPLACED by the final
	// snapshot ("Hello world"), not concatenated as additive content.
	assert.Equal(t, "Hello world", msgs[1].Content, "msgs[1].Content = %q, want exactly %q", msgs[1].Content, "Hello world")
}

// TestIncrementalSync_ClaudeAgentIDLinksIncrementally covers the cross-
// sync subagent linkage case: the first sync stores an assistant
// tool_use row with no subagent_session_id, and a later sync appends a
// tool_result whose toolUseResult.agentId should populate the
// already-stored tool_call without forcing a full message replacement.
func TestIncrementalSync_ClaudeAgentIDLinksIncrementally(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	parentInitial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"id":"msg_one","content":[{"type":"tool_use","id":"toolu_late","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
	)

	path := env.WriteClaudeSession(
		t, "proj-late-link", "parent-late-link.jsonl", parentInitial,
	)

	subContent := testjsonl.NewSessionBuilder().
		AddClaudeUserWithSessionID(
			syncenv.TsEarly, "do thing", "parent-late-link",
		).
		AddClaudeAssistant(syncenv.TsEarlyS5, "done").
		String()
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-late-link", "parent-late-link",
			"subagents", "agent-childlate.jsonl",
		),
		subContent,
	)

	env.Engine.SyncAll(t.Context(), nil)

	// Linkage starts empty (the toolUseResult hasn't appeared yet).
	var assistantMessageID int64
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT id
		FROM messages
		WHERE session_id = ? AND ordinal = 1`,
		"parent-late-link",
	).Scan(&assistantMessageID), "query message id before append")

	var got sql.NullString
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT subagent_session_id
		FROM tool_calls
		WHERE session_id = ? AND tool_use_id = ?`,
		"parent-late-link", "toolu_late",
	).Scan(&got), "query before append")
	if got.Valid {
		require.Empty(t, got.String, "subagent_session_id = %q before tool_result, want empty", got.String)
	}

	// Append a tool_result with toolUseResult.agentId pointing at
	// the existing subagent session. Incremental parse will return
	// ErrClaudeIncrementalNeedsFullParse so the engine must full-
	// parse with ForceReplace to update the stored tool_call row.
	toolResult := `{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"r1","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_late","content":"done\u0000\u0001"}]},"toolUseResult":{"status":"completed","agentId":"childlate"}}`
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(toolResult + "\n")
	f.Close()
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	var gotMessageID int64
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT id
		FROM messages
		WHERE session_id = ? AND ordinal = 1`,
		"parent-late-link",
	).Scan(&gotMessageID), "query message id after append")

	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT subagent_session_id
		FROM tool_calls
		WHERE session_id = ? AND tool_use_id = ?`,
		"parent-late-link", "toolu_late",
	).Scan(&got), "query after append")
	assert.Equal(t, assistantMessageID, gotMessageID, "assistant message row should remain in place during incremental linkage")
	assert.Equal(t, "agent-childlate", got.String, "subagent_session_id = %q, want %q", got.String, "agent-childlate")
	msgs := syncenv.FetchMessages(t, env.DB, "parent-late-link")
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "done", msgs[1].ToolCalls[0].ResultContent)
	assert.Equal(t, len("done"), msgs[1].ToolCalls[0].ResultContentLength)
}

// A Codex incremental decline must be logged with a provider-agnostic
// fallback reason, not as appended Claude lines.
func TestIncrementalSync_CodexFallbackLogIsProviderAgnostic(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentCodex)
	uuid := "c1d2e3f4-1234-4abc-9def-0123456789ab"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/workspace/project", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "hello").
		String()
	path := env.WriteCodexSession(
		t, filepath.Join("2026", "07", "14"),
		"rollout-2026-07-14T12-00-00-"+uuid+".jsonl", content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	spawnEnd := `{"timestamp":"2024-01-01T10:01:05Z","type":"event_msg","payload":{"type":"collab_agent_spawn_end","call_id":"call_spawn","new_thread_id":"11111111-2222-4333-8444-555555555555","status":"pending_init"}}`
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(spawnEnd + "\n")
	f.Close()
	require.NoError(t, writeErr, "append")

	logBuf := testutil.CaptureLog(t)

	env.Engine.SyncPaths([]string{path})

	logs := logBuf.String()
	require.Contains(t, logs, "full parse codex "+path+": subagent event",
		"appended spawn-end event should force the full-parse fallback")
	assert.NotContains(t, logs, "Claude",
		"codex fallback must not be described as appended Claude lines")
}

func TestIncrementalSync_FirstImportsHaveNoFullParseCause(t *testing.T) {
	env := syncenv.Setup(t)
	for _, id := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"} {
		env.WriteClaudeSession(t, "proj", id+".jsonl", testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("hello", syncenv.TsEarly)))
		env.WriteCodexSession(t, filepath.Join("2026", "07", "14"), "rollout-2026-07-14T12-00-00-"+id+".jsonl", testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(id, "/workspace/project", "user", syncenv.TsEarly),
			testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
		))
	}
	logs := testutil.CaptureLog(t)
	require.Equal(t, 4, env.Engine.SyncAll(t.Context(), nil).Synced)
	assert.NotContains(t, logs.String(), "full parse claude ")
	assert.NotContains(t, logs.String(), "full parse codex ")
}

func TestIncrementalSync_ClaudeRestoredSourceFullParseCause(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	path := env.WriteClaudeSession(t, "proj", "restored.jsonl", testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("first", syncenv.TsEarly),
		testjsonl.ClaudeAssistantJSON("answer", syncenv.TsEarlyS1),
	))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	marked, err := env.DB.MarkSessionSourceMissing(t.Context(), "local", "claude", "restored", path)
	require.NoError(t, err)
	require.True(t, marked)
	appendClaudeSplitLines(t, path, testjsonl.ClaudeUserJSON("continued", syncenv.TsEarlyS5))
	logs := testutil.CaptureLog(t)
	env.Engine.SyncPaths([]string{path})
	assert.Equal(t, 1, strings.Count(logs.String(), "full parse claude "))
	assert.Contains(t, logs.String(), "full parse claude "+path+": source restored")
	session, err := env.DB.GetSessionFull(t.Context(), "restored")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt)
	syncenv.AssertSessionMessageCount(t, env.DB, "restored", 3)
}

func TestIncrementalSync_CodexSameSizeFullParseCause(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentCodex)
	uuid := "c1d2e3f4-1234-4abc-9def-0123456789ae"
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project", "user", syncenv.TsEarly),
		testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(t, filepath.Join("2026", "07", "14"), "rollout-2026-07-14T12-00-00-"+uuid+".jsonl", content)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(content, "hello", "other", 1)), 0o644))
	logs := testutil.CaptureLog(t)
	env.Engine.SyncPaths([]string{path})
	assert.Contains(t, logs.String(), "full parse codex "+path+": mtime changed, size unchanged")
}

func TestIncrementalSync_ClaudeRefreshFullParseCause(t *testing.T) {
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	path := env.WriteClaudeSession(t, "proj", "refresh.jsonl", testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON("hello", syncenv.TsEarly),
		testjsonl.ClaudeAssistantJSON("hello", syncenv.TsEarlyS1),
	))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	logs := testutil.CaptureLog(t)
	require.NoError(t, env.Engine.SyncSingleSessionContext(t.Context(), "refresh"))
	assert.NotContains(t, logs.String(), "full parse claude "+path)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(content), "hello", "other", 1)), 0o644))
	require.NoError(t, env.Engine.SyncSingleSessionContext(t.Context(), "refresh"))
	assert.Contains(t, logs.String(), "full parse claude "+path+": rewritten in place")
}

// A plain tool_result (no toolUseResult.agentId) appended after its
// tool_use was stored must stay on the incremental path: the parser
// emits a result-only link, the stored tool_call gains the result
// content, and the tool-result-only carrier line is not stored as a
// message (parity with the full parser's pairAndFilter).
func TestIncrementalSync_ClaudePlainToolResultLinksIncrementally(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"id":"msg_one","content":[{"type":"tool_use","id":"toolu_plain","name":"Bash","input":{"command":"ls"}}],"stop_reason":"tool_use"}}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-plain-result", "parent-plain-result.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	var assistantMessageID int64
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT id
		FROM messages
		WHERE session_id = ? AND ordinal = 1`,
		"parent-plain-result",
	).Scan(&assistantMessageID), "query message id before append")

	toolResult := `{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"r1","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_plain","content":"file-a\nfile-b"}]}}`
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(toolResult + "\n")
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	var gotMessageID int64
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT id
		FROM messages
		WHERE session_id = ? AND ordinal = 1`,
		"parent-plain-result",
	).Scan(&gotMessageID), "query message id after append")
	assert.Equal(t, assistantMessageID, gotMessageID,
		"assistant row must survive the append (incremental, not replace)")

	msgs := syncenv.FetchMessages(t, env.DB, "parent-plain-result")
	require.Len(t, msgs, 2,
		"tool-result-only carrier must not be stored as a message")
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "file-a\nfile-b", msgs[1].ToolCalls[0].ResultContent)
	assert.Equal(t, len("file-a\nfile-b"),
		msgs[1].ToolCalls[0].ResultContentLength)
}

// Rewinding onto an entry that the full parser resolves in its DAG
// but that never became a stored message row (here a tool-result-only
// carrier dropped by pairAndFilter) must trigger a full parse, not a
// linear append: the full parser treats the branch as a small-gap
// retry and drops the superseded answer.
func TestIncrementalSync_ClaudeRewindOntoFilteredCarrierFullParses(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:01Z","message":{"id":"msg_1","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}]}}`,
		`{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2024-01-01T10:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"out"}]}}`,
		`{"type":"assistant","uuid":"a2","parentUuid":"u2","timestamp":"2024-01-01T10:00:03Z","message":{"id":"msg_2","content":[{"type":"text","text":"first answer"}]}}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-rewind", "parent-rewind.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	// The carrier u2 is filtered from stored messages but resolvable
	// in the full parser's DAG.
	msgs := syncenv.FetchMessages(t, env.DB, "parent-rewind")
	require.Len(t, msgs, 3, "carrier must not be stored")

	appended := `{"type":"assistant","uuid":"a3","parentUuid":"u2","timestamp":"2024-01-01T10:01:00Z","message":{"id":"msg_3","content":[{"type":"text","text":"retry answer"}]}}`
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(appended + "\n")
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	msgs = syncenv.FetchMessages(t, env.DB, "parent-rewind")
	var contents []string
	for _, m := range msgs {
		contents = append(contents, m.Content)
	}
	assert.NotContains(t, contents, "first answer",
		"full parse follows the retry branch and drops the old answer")
	assert.Contains(t, contents, "retry answer")
}

// A linear-bound session (chain routed through an attachment line, as
// every real CLI transcript is) keeps appending incrementally across
// chain breaks: the stored claude_linear_parse verdict tells the
// incremental parser that the full parser ignores parent uuids for
// this file.
func TestIncrementalSync_ClaudeLinearBoundChainBreakStaysIncremental(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"attachment","uuid":"att-0","timestamp":"2024-01-01T10:00:00Z","attachment":{"type":"task_reminder"}}`,
		`{"type":"user","uuid":"u1","parentUuid":"att-0","timestamp":"2024-01-01T10:00:00Z","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:01Z","message":{"id":"msg_1","content":[{"type":"text","text":"hi"}]}}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-linear-bound", "parent-linear-bound.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	var assistantMessageID int64
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT id
		FROM messages
		WHERE session_id = ? AND ordinal = 1`,
		"parent-linear-bound",
	).Scan(&assistantMessageID), "query message id before append")

	// The appended chain routes through a fresh attachment whose
	// parent lives in the stored region — a chain break for the
	// incremental parser, invisible to the full parser.
	appended := testjsonl.JoinJSONL(
		`{"type":"attachment","uuid":"att-1","parentUuid":"a1","timestamp":"2024-01-01T10:01:00Z","attachment":{"type":"task_reminder"}}`,
		`{"type":"user","uuid":"u2","parentUuid":"att-1","timestamp":"2024-01-01T10:01:01Z","message":{"content":"next"}}`,
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(appended)
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	var gotMessageID int64
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT id
		FROM messages
		WHERE session_id = ? AND ordinal = 1`,
		"parent-linear-bound",
	).Scan(&gotMessageID), "query message id after append")
	assert.Equal(t, assistantMessageID, gotMessageID,
		"append must stay on the incremental path (no row replacement)")

	msgs := syncenv.FetchMessages(t, env.DB, "parent-linear-bound")
	require.Len(t, msgs, 3)
	assert.Equal(t, "next", msgs[2].Content)
}

func TestIncrementalSync_ClaudeAgentIDLinkUsesRemotePrefix(t *testing.T) {
	t.Parallel()
	claudeDir := t.TempDir()
	database := dbtest.OpenTestDB(t)
	env := &syncenv.Env{ClaudeDir: claudeDir, DB: database}
	env.Engine = sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {claudeDir},
		},
		Machine:  "host",
		IDPrefix: "host~",
	})

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_prefix","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}]}}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-prefix-link", "parent-prefix-link.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	toolResult := `{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"r1","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_prefix","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"childprefix"}}`
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(toolResult + "\n")
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	var got string
	require.NoError(t, database.Reader().QueryRow(t.Context(), `
		SELECT subagent_session_id
		FROM tool_calls
		WHERE session_id = ? AND tool_use_id = ?`,
		"host~parent-prefix-link", "toolu_prefix",
	).Scan(&got), "query prefixed link")
	assert.Equal(t, "host~agent-childprefix", got)
}

func TestIncrementalSync_ClaudeAgentIDLinksToolUseFromSameAppend(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-same-append-link", "parent-same-append-link.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appended := testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"id":"msg_one","content":[{"type":"tool_use","id":"toolu_same_append","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"r1","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_same_append","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"childsameappend"}}`,
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(appended)
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionMessageCount(t, env.DB, "parent-same-append-link", 2)
	var got sql.NullString
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT subagent_session_id
		FROM tool_calls
		WHERE session_id = ? AND tool_use_id = ?`,
		"parent-same-append-link", "toolu_same_append",
	).Scan(&got), "query after append")
	assert.Equal(t, "agent-childsameappend", got.String)
}

func TestIncrementalSync_ClaudeAgentIDUsesFirstLinkAndLatestResult(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-multiple-links", "parent-multiple-links.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appended := testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_multiple_links","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"r1","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_multiple_links","content":"partial"}]},"toolUseResult":{"status":"running","agentId":"firstchild"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:03Z","uuid":"r2","parentUuid":"r1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_multiple_links","content":"final"}]},"toolUseResult":{"status":"completed","agentId":"laterchild"}}`,
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(appended)
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "parent-multiple-links")
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "agent-firstchild", msgs[1].ToolCalls[0].SubagentSessionID)
	assert.Equal(t, "final", msgs[1].ToolCalls[0].ResultContent)
	assert.Equal(t, len("final"), msgs[1].ToolCalls[0].ResultContentLength)
}

func TestIncrementalSync_ClaudeAgentIDPreservesExistingSubagentLink(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_first_link","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}]}}`,
		`{"type":"queue-operation","operation":"enqueue","timestamp":"2024-01-01T10:00:02Z","sessionId":"parent-first-link","content":"{\"task_id\":\"queuefirst\",\"tool_use_id\":\"toolu_first_link\",\"description\":\"d\",\"task_type\":\"local_agent\"}"}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-first-link", "parent-first-link.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	toolResult := `{"type":"user","timestamp":"2024-01-01T10:00:03Z","uuid":"r1","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_first_link","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"laterresult"}}`
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(toolResult + "\n")
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	var got string
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT subagent_session_id
		FROM tool_calls
		WHERE session_id = ? AND tool_use_id = ?`,
		"parent-first-link", "toolu_first_link",
	).Scan(&got), "query after append")
	assert.Equal(t, "agent-queuefirst", got)
}

func TestIncrementalSync_ClaudeAgentIDDoesNotLinkNonSubagentTool(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-read-link", "parent-read-link.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appended := testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_read_link","name":"Read","input":{"file_path":"README.md"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"r1","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_read_link","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"notasubagent"}}`,
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(appended)
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	var got sql.NullString
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT subagent_session_id
		FROM tool_calls
		WHERE session_id = ? AND tool_use_id = ?`,
		"parent-read-link", "toolu_read_link",
	).Scan(&got), "query after append")
	assert.False(t, got.Valid)
}

func TestIncrementalSync_ClaudeAgentIDMissingToolCallAdvancesCursor(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-missing-link", "parent-missing-link.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appended := `{"type":"user","isMeta":true,"timestamp":"2024-01-01T10:00:01Z","uuid":"r1","parentUuid":"u1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_missing","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"missingchild"}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(appended)
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	info, err := os.Stat(path)
	require.NoError(t, err, "stat appended transcript")
	sess, err := env.DB.GetSessionFull(t.Context(), "parent-missing-link")
	require.NoError(t, err, "get session after append")
	require.NotNil(t, sess.FileSize)
	assert.Equal(t, info.Size(), *sess.FileSize)
	assert.True(t, sess.LastWriteIncremental)
	syncenv.AssertSessionMessageCount(t, env.DB, "parent-missing-link", 1)
}

func TestIncrementalSync_ClaudeMetaAgentIDResultMatchesFullParse(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_meta_link","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}]}}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-meta-link", "parent-meta-link.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appended := `{"type":"user","isMeta":true,"timestamp":"2024-01-01T10:00:02Z","uuid":"r1","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_meta_link","content":"meta-only output"}]},"toolUseResult":{"status":"completed","agentId":"metachild"}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, writeErr := f.WriteString(appended)
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, writeErr, "append")

	env.Engine.SyncPaths([]string{path})

	assertToolCall := func(stage string) {
		msgs := syncenv.FetchMessages(t, env.DB, "parent-meta-link")
		require.Len(t, msgs, 2, stage)
		require.Len(t, msgs[1].ToolCalls, 1, stage)
		assert.Equal(t, "agent-metachild", msgs[1].ToolCalls[0].SubagentSessionID, stage)
		assert.Empty(t, msgs[1].ToolCalls[0].ResultContent, stage)
		assert.Zero(t, msgs[1].ToolCalls[0].ResultContentLength, stage)
	}
	assertToolCall("incremental parse")

	env.Engine.ResyncAll(t.Context(), nil)
	assertToolCall("full parse")
}

func TestIncrementalSync_ClaudeCrossSyncToolResultFallback(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"u1","message":{"content":"go"},"cwd":"/tmp"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:00:01Z","uuid":"a1","parentUuid":"u1","message":{"id":"msg_tool","content":[{"type":"tool_use","id":"toolu_cross","name":"Read","input":{"file_path":"README.md"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
	)
	path := env.WriteClaudeSession(
		t, "proj-cross-tool", "cross-tool.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appended := `{"type":"user","timestamp":"2024-01-01T10:00:02Z","uuid":"r1","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_cross","content":"done"}]}}` + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append tool_result")
	require.NoError(t, f.Close())

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "cross-tool")
	require.Len(t, msgs, 2)
	require.Len(t, msgs[1].ToolCalls, 1)
	assert.Equal(t, "done", msgs[1].ToolCalls[0].ResultContent, "result_content")
}

func TestIncrementalSync_CodexAppend(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"inc-cx", "/tmp/proj",
			"codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-20240101-inc-cx.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	before := syncenv.FetchMessages(t, env.DB, "codex:inc-cx")
	require.Len(t, before, 1)
	firstMessageID := before[0].ID

	// Append new messages.
	appended := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON(
			"assistant", "world", syncenv.TsEarlyS5,
		),
	)
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	f.Close()
	require.NoError(t, err, "append")

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "codex:inc-cx")
	require.Len(t, msgs, 2)
	assert.Equal(t, firstMessageID, msgs[0].ID,
		"incremental append must preserve the existing message row")
	assert.Equal(t, "hello", msgs[0].Content)
	assert.Equal(t, "world", msgs[1].Content)
	assert.Equal(t, []string{"user", "assistant"},
		[]string{msgs[0].Role, msgs[1].Role})

	// Verify session_id on all messages.
	for i, m := range msgs {
		assert.Equal(t, "codex:inc-cx", m.SessionID, "msgs[%d].SessionID = %q, want codex:inc-cx", i, m.SessionID)
	}

	sess, err := env.DB.GetSessionFull(t.Context(), "codex:inc-cx")
	require.NoError(t, err, "GetSessionFull after append")
	require.NotNil(t, sess)
	assert.True(t, sess.LastWriteIncremental)
	assert.Equal(t, 2, sess.NextOrdinal)
	assert.Equal(t, 2, sess.MessageCount)
	assert.Equal(t, 1, sess.UserMessageCount)
}

func TestIncrementalSync_CodexPreviewAfterWrappers(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentCodex)
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON("preview", "/tmp/proj", "codex_cli_rs", syncenv.TsEarly),
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-1"}}`,
		testjsonl.CodexMsgJSON("user", "<command-name>/model</command-name>", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(t, filepath.Join("2024", "01", "01"), "rollout-20240101-preview.jsonl", initial)
	env.Engine.SyncAll(t.Context(), nil)
	appendAndSync := func(content string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("user", content, syncenv.TsEarlyS5)))
		require.NoError(t, err)
		require.NoError(t, f.Close())
		env.Engine.SyncPaths([]string{path})
	}
	appendAndSync("<system-reminder>context</system-reminder>")
	sess, err := env.DB.GetSessionFull(t.Context(), "codex:preview")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Nil(t, sess.FirstMessage)
	assert.True(t, sess.LastWriteIncremental)
	appendAndSync("<system-reminder>context</system-reminder> repair the build")
	sess, err = env.DB.GetSessionFull(t.Context(), "codex:preview")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, new("repair the build"), sess.FirstMessage)
	assert.False(t, sess.LastWriteIncremental)
}

func TestSyncPathsCodexSameStatInPlaceRewriteRejectedByCheckpoint(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentCodex)

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229f5"
	original := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "alpha request", syncenv.TsEarlyS1),
	)
	rewritten := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "bravo request", syncenv.TsEarlyS1),
	)
	require.Len(t, rewritten, len(original), "transcript fixtures must have equal length")
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl", original,
	)
	env.Engine.SyncAll(t.Context(), nil)

	before, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.FileHash)
	beforeHash := *before.FileHash
	beforeInfo, err := os.Stat(path)
	require.NoError(t, err)
	beforeChangeTime, ok := sync.FileChangeTime(path, beforeInfo)
	require.True(t, ok)
	env.Engine.InjectSkipCache(map[string]int64{
		path: beforeInfo.ModTime().UnixNano(),
	})

	require.NoError(t, os.WriteFile(path, []byte(rewritten), 0o644))
	// Establish a distinct change time even when Windows writes share a clock tick.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.NoError(c, os.Chtimes(path, beforeInfo.ModTime(), beforeInfo.ModTime()))
		info, err := os.Stat(path)
		require.NoError(c, err)
		changeTime, ok := sync.FileChangeTime(path, info)
		require.True(c, ok)
		assert.NotEqual(c, beforeChangeTime, changeTime)
	}, 2*time.Second, time.Millisecond)
	afterInfo, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, beforeInfo.Size(), afterInfo.Size(), "rewrite must keep file size")
	require.Equal(t, beforeInfo.ModTime(), afterInfo.ModTime(), "rewrite must keep mtime")
	require.True(t, os.SameFile(beforeInfo, afterInfo), "rewrite must keep file identity")

	env.Engine.SyncPaths([]string{path})

	// The stored change-time no longer matches after the rewrite, so the
	// checkpoint no-op path must decline and the engine must re-parse the
	// rewritten bytes.
	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, msgs, 1)
	assert.Equal(t, "bravo request", msgs[0].Content,
		"a same-stat rewrite must be re-parsed, not trusted")
	after, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.FileHash)
	assert.NotEqual(t, beforeHash, *after.FileHash,
		"the re-parse must refresh the stored hash")
	cp, ok, err := env.DB.GetParserCheckpoint(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, int64(len(original)), cp.Offset,
		"the rewritten bytes keep the same length, so the offset stays")
}

func TestSyncAllCodexPathRewriterSameStatRewriteUsesContentHash(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	database := dbtest.OpenTestDB(t)
	firstRoot := filepath.Join(t.TempDir(), "sessions")
	secondRoot := filepath.Join(t.TempDir(), "sessions")
	const (
		uuid       = "019eb791-cf7d-75c1-8439-9ed74c1229f6"
		remoteRoot = "/home/test/.codex/sessions"
	)
	original := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "alpha request", syncenv.TsEarlyS1),
	)
	rewritten := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "bravo request", syncenv.TsEarlyS1),
	)
	require.Len(t, rewritten, len(original), "transcript fixtures must have equal length")
	relPath := filepath.Join(
		"2024", "01", "01",
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	firstPath := filepath.Join(firstRoot, relPath)
	secondPath := filepath.Join(secondRoot, relPath)
	dbtest.WriteTestFile(t, firstPath, []byte(original))
	firstInfo, err := os.Stat(firstPath)
	require.NoError(t, err)
	dbtest.WriteTestFile(t, secondPath, []byte(rewritten))
	require.NoError(t, os.Chtimes(secondPath, firstInfo.ModTime(), firstInfo.ModTime()))
	secondInfo, err := os.Stat(secondPath)
	require.NoError(t, err)
	require.Equal(t, firstInfo.Size(), secondInfo.Size())
	require.Equal(t, firstInfo.ModTime(), secondInfo.ModTime())

	rewriter := func(path string) string {
		for _, root := range []string{firstRoot, secondRoot} {
			rel, relErr := filepath.Rel(root, path)
			if relErr == nil && !strings.HasPrefix(rel, "..") {
				return "host:" + filepath.ToSlash(filepath.Join(remoteRoot, rel))
			}
		}
		return "host:" + filepath.ToSlash(path)
	}
	firstEngine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {firstRoot}},
		Machine:   "host", IDPrefix: "host~", PathRewriter: rewriter, Ephemeral: true,
	})
	syncenv.RunSyncAndAssert(t, firstEngine, sync.SyncStats{TotalSessions: 1, Synced: 1})
	before, err := database.GetSessionFull(t.Context(), "host~codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.FileHash)
	beforeHash := *before.FileHash

	secondEngine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {secondRoot}},
		Machine:   "host", IDPrefix: "host~", PathRewriter: rewriter, Ephemeral: true,
	})
	syncenv.RunSyncAndAssert(t, secondEngine, sync.SyncStats{TotalSessions: 1, Synced: 1})

	msgs := syncenv.FetchMessages(t, database, "host~codex:"+uuid)
	require.Len(t, msgs, 1)
	assert.Equal(t, "bravo request", msgs[0].Content)
	after, err := database.GetSessionFull(t.Context(), "host~codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.FileHash)
	assert.False(t, after.LastWriteIncremental)
	assert.NotEqual(t, beforeHash, *after.FileHash)
	wantHash, err := sourcefile.ComputeFileHash(secondPath)
	require.NoError(t, err)
	assert.Equal(t, wantHash, *after.FileHash)
}

func TestIncrementalSync_CodexLifecycleTailUpdatesTermination(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229e7"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
		`{"type":"event_msg","timestamp":"2024-01-01T10:00:02Z","payload":{"type":"task_complete"}}`,
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	before := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, before, 1)
	firstMessageID := before[0].ID
	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after initial parse")
	require.NotNil(t, sess)
	require.NotNil(t, sess.TerminationStatus)
	assert.Equal(t, "awaiting_user", *sess.TerminationStatus)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for task_started append")
	_, err = f.WriteString(
		`{"type":"event_msg","timestamp":"2024-01-01T10:00:03Z","payload":{"type":"task_started"}}` + "\n",
	)
	require.NoError(t, err, "append task_started")
	require.NoError(t, f.Close())
	env.Engine.SyncPaths([]string{path})

	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after task_started")
	require.NotNil(t, sess)
	require.NotNil(t, sess.TerminationStatus)
	assert.Equal(t, "tool_call_pending", *sess.TerminationStatus)
	assert.True(t, sess.LastWriteIncremental)
	afterStarted := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, afterStarted, 1)
	assert.Equal(t, firstMessageID, afterStarted[0].ID,
		"message-less lifecycle tail must not replace messages")

	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for task_complete append")
	_, err = f.WriteString(
		`{"type":"event_msg","timestamp":"2024-01-01T10:00:04Z","payload":{"type":"task_complete"}}` + "\n",
	)
	require.NoError(t, err, "append task_complete")
	require.NoError(t, f.Close())
	env.Engine.SyncPaths([]string{path})

	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after task_complete")
	require.NotNil(t, sess)
	require.NotNil(t, sess.TerminationStatus)
	assert.Equal(t, "awaiting_user", *sess.TerminationStatus)
	assert.True(t, sess.LastWriteIncremental)
	afterComplete := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, afterComplete, 1)
	assert.Equal(t, firstMessageID, afterComplete[0].ID)

	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for message-bearing lifecycle append")
	_, err = f.WriteString(testjsonl.JoinJSONL(
		`{"type":"event_msg","timestamp":"2024-01-01T10:00:05Z","payload":{"type":"task_started"}}`,
		testjsonl.CodexMsgJSON(
			"assistant", "working", "2024-01-01T10:00:06Z",
		),
	))
	require.NoError(t, err, "append message-bearing lifecycle tail")
	require.NoError(t, f.Close())
	env.Engine.SyncPaths([]string{path})

	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after message-bearing tail")
	require.NotNil(t, sess)
	require.NotNil(t, sess.TerminationStatus)
	assert.Equal(t, "tool_call_pending", *sess.TerminationStatus)
	assert.True(t, sess.LastWriteIncremental)
	afterMessage := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, afterMessage, 2)
	assert.Equal(t, firstMessageID, afterMessage[0].ID)
	assert.Equal(t, "working", afterMessage[1].Content)
}

func TestIncrementalSync_CodexStaleProjectForcesFullReparse(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229e8"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/home/user/code/agentsview", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	before, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.Equal(t, "agentsview", before.Project)
	require.NoError(t, env.DB.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"UPDATE sessions SET project = ? WHERE id = ?",
			"roborev_ci_28293_3831737461", "codex:"+uuid,
		)
		return err
	}))

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(
		testjsonl.CodexMsgJSON("assistant", "world", syncenv.TsEarlyS5) + "\n",
	)
	require.NoError(t, err, "append assistant message")
	require.NoError(t, f.Close())
	env.Engine.SyncPaths([]string{path})

	after, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, "agentsview", after.Project)
	assert.False(t, after.LastWriteIncremental,
		"project repair must use the authoritative full parse")
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 2)
}

func TestSyncSingleSessionCodexAppendForcesFullReplacement(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229e9"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl", initial,
	)
	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"Original title"}`+"\n",
	), 0o644))
	env.Engine.SyncAll(t.Context(), nil)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(
		testjsonl.CodexMsgJSON("assistant", "world", syncenv.TsEarlyS5) + "\n",
	)
	require.NoError(t, err, "append assistant message")
	require.NoError(t, f.Close())

	require.NoError(t, env.Engine.SyncSingleSession("codex:"+uuid))

	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	require.NotNil(t, sess.SessionName)
	assert.Equal(t, "Original title", *sess.SessionName)
	assert.False(t, sess.LastWriteIncremental,
		"per-file ForceParse must take the full replacement path")
	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, msgs, 2)
	assert.Equal(t, []string{"hello", "world"},
		[]string{msgs[0].Content, msgs[1].Content})
}

func TestSyncPathsCodexEqualFingerprintTitleOnlyRefreshesName(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229eb"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "keep this message", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl", initial,
	)
	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"Original title"}`+"\n",
	), 0o644))
	transcriptTime := time.Now().Add(-2 * time.Hour)
	indexTime := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime))
	require.NoError(t, os.Chtimes(indexPath, indexTime, indexTime))
	env.Engine.SyncAll(t.Context(), nil)

	before, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.SessionName)
	require.NotNil(t, before.FileSize)
	require.NotNil(t, before.FileMtime)
	assert.Equal(t, "Original title", *before.SessionName)
	rolloutInfo, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, rolloutInfo.Size(), *before.FileSize,
		"stored transcript size precondition")
	require.Less(t, rolloutInfo.ModTime().UnixNano(), *before.FileMtime,
		"index mtime must determine the composite fingerprint")

	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"Renamed title"}`+"\n",
	), 0o644))
	storedMtime := time.Unix(0, *before.FileMtime)
	require.NoError(t, os.Chtimes(indexPath, storedMtime, storedMtime),
		"restore index mtime after title-only rewrite")
	indexInfo, err := os.Stat(indexPath)
	require.NoError(t, err)
	require.Equal(t, *before.FileMtime, indexInfo.ModTime().UnixNano(),
		"title-only rewrite keeps the stored composite mtime")

	env.Engine.SyncPaths([]string{path})

	after, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.SessionName)
	assert.Equal(t, "Renamed title", *after.SessionName)
	assert.False(t, after.LastWriteIncremental,
		"title refresh must use an authoritative full replacement")
	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, msgs, 1)
	assert.Equal(t, "keep this message", msgs[0].Content)
}

func TestSyncPathsCodexIndexEventReloadsSameStatTitle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229f7"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "keep this message", syncenv.TsEarlyS1),
	)
	env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl", initial,
	)
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	original := `{"id":"` + uuid + `","thread_name":"Alpha title"}` + "\n"
	rewritten := `{"id":"` + uuid + `","thread_name":"Bravo title"}` + "\n"
	require.Len(t, rewritten, len(original), "index fixtures must have equal length")
	require.NoError(t, os.WriteFile(indexPath, []byte(original), 0o644))
	stableTime := time.Unix(1_800_000_000, 456_000_000)
	require.NoError(t, os.Chtimes(indexPath, stableTime, stableTime))
	env.Engine.SyncAll(t.Context(), nil)

	before, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.SessionName)
	assert.Equal(t, "Alpha title", *before.SessionName)
	indexInfo, err := os.Stat(indexPath)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(indexPath, []byte(rewritten), 0o644))
	require.NoError(t, os.Chtimes(indexPath, indexInfo.ModTime(), indexInfo.ModTime()))
	rewrittenInfo, err := os.Stat(indexPath)
	require.NoError(t, err)
	require.Equal(t, indexInfo.Size(), rewrittenInfo.Size())
	require.Equal(t, indexInfo.ModTime(), rewrittenInfo.ModTime())

	env.Engine.SyncPaths([]string{indexPath})

	after, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.SessionName)
	assert.Equal(t, "Bravo title", *after.SessionName)
	assert.False(t, after.LastWriteIncremental,
		"index event refresh must use a full replacement")
}

func TestWatcherOverflowReloadsSameStatCodexIndexTitle(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229f8"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "keep overflow message", syncenv.TsEarlyS1),
	)
	env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl", initial,
	)
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	original := `{"id":"` + uuid + `","thread_name":"Alpha title"}` + "\n"
	rewritten := `{"id":"` + uuid + `","thread_name":"Bravo title"}` + "\n"
	require.Len(t, rewritten, len(original), "index fixtures must have equal length")
	require.NoError(t, os.WriteFile(indexPath, []byte(original), 0o644))
	stableTime := time.Unix(1_800_000_001, 456_000_000)
	require.NoError(t, os.Chtimes(indexPath, stableTime, stableTime))
	env.Engine.SyncAll(t.Context(), nil)

	before, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.SessionName)
	assert.Equal(t, "Alpha title", *before.SessionName)
	indexInfo, err := os.Stat(indexPath)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(indexPath, []byte(rewritten), 0o644))
	require.NoError(t, os.Chtimes(indexPath, indexInfo.ModTime(), indexInfo.ModTime()))
	rewrittenInfo, err := os.Stat(indexPath)
	require.NoError(t, err)
	require.Equal(t, indexInfo.Size(), rewrittenInfo.Size())
	require.Equal(t, indexInfo.ModTime(), rewrittenInfo.ModTime())

	require.NoError(t, env.Engine.ReconcileWatchRootsAfterLostEvents(
		t.Context(), nil, true,
	))
	after, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.NotNil(t, after.SessionName)
	assert.Equal(t, "Bravo title", *after.SessionName)
	assert.False(t, after.LastWriteIncremental)
	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, msgs, 1)
	assert.Equal(t, "keep overflow message", msgs[0].Content)
}

// TestIncrementalSync_CodexStoresEffectiveMtime pins that the incremental
// append path persists the same session_index.jsonl-folded effective mtime a
// full Codex parse stores (parser.CodexEffectiveMtime). Without it an
// incrementally-synced Codex session would carry the plain rollout mtime,
// leaving the stored file_mtime on a different basis than the effective
// File.Mtime parse-diff's raced guard reads -- which would let an index newer
// than the rollout mask genuine transcript drift as raced.
func TestIncrementalSync_CodexStoresEffectiveMtime(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl", initial,
	)
	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, []byte(
		`{"id":"`+uuid+`","thread_name":"Title",`+
			`"updated_at":"2024-01-01T10:00:00Z"}`+"\n",
	), 0o644))
	base := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(path, base, base), "chtimes initial session")
	require.NoError(t, os.Chtimes(indexPath, base, base), "chtimes initial index")
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 1)

	// Append an assistant message so the next sync takes the incremental
	// append path (the title is unchanged, so no index-rename full parse).
	appended := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("assistant", "world", syncenv.TsEarlyS5),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, f.Close())
	require.NoError(t, err, "append")

	// Push the index strictly past the rollout so the effective mtime differs
	// from the plain rollout mtime.
	rollTime := time.Now().Add(-30 * time.Minute)
	require.NoError(t, os.Chtimes(path, rollTime, rollTime), "chtimes rollout")
	require.NoError(t, os.Chtimes(
		indexPath, rollTime.Add(time.Hour), rollTime.Add(time.Hour),
	), "chtimes index")

	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 2)
	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "session present")
	require.NotNil(t, sess.FileMtime, "file_mtime stored")
	assert.True(t, sess.LastWriteIncremental,
		"an unchanged-title append should stay on the incremental path")

	// Compare against re-stats (not the requested Chtimes values) so the
	// assertion is robust to filesystem mtime granularity.
	idxInfo, err := os.Stat(indexPath)
	require.NoError(t, err, "stat index")
	rollInfo, err := os.Stat(path)
	require.NoError(t, err, "stat rollout")
	assert.Equal(t, idxInfo.ModTime().UnixNano(), *sess.FileMtime,
		"incremental Codex write stores the index-folded effective mtime")
	assert.Greater(t, *sess.FileMtime, rollInfo.ModTime().UnixNano(),
		"effective mtime exceeds the plain rollout mtime")
}

func TestIncrementalSync_CodexPartialTailCommitsOnlySafeRecords(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	env := syncenv.Setup(t)

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229e4"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 1)

	completeTail := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("assistant", "world", syncenv.TsEarlyS5),
	)
	partialLine := testjsonl.CodexMsgJSON(
		"assistant", "completed later", "2024-01-01T10:00:10Z",
	)
	partialAt := len(partialLine) / 2
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(completeTail)
	require.NoError(t, err, "append complete message")
	_, err = f.WriteString(partialLine[:partialAt])
	require.NoError(t, err, "append partial trailing JSON")
	require.NoError(t, f.Close(), "close after append")

	env.Engine.SyncPaths([]string{path})
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 2)

	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "session present")
	require.NotNil(t, sess.FileSize, "file_size stored")
	require.NotNil(t, sess.FileHash, "file_hash stored")
	require.True(t, sess.LastWriteIncremental)

	safeSize := int64(len(initial) + len(completeTail))
	require.Equal(t, safeSize, *sess.FileSize,
		"incremental cursor stops before the partial record")
	safePrefix, err := os.ReadFile(path)
	require.NoError(t, err, "read live transcript")
	sum := sha256.Sum256(safePrefix[:safeSize])
	wantHash := hex.EncodeToString(sum[:])
	assert.Equal(t, wantHash, *sess.FileHash,
		"stored Codex hash covers only the committed safe prefix")

	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "reopen for append")
	_, err = f.WriteString(partialLine[partialAt:] + "\n")
	require.NoError(t, err, "complete partial record")
	_, err = f.WriteString(testjsonl.CodexMsgJSON(
		"assistant", "after partial", "2024-01-01T10:00:11Z",
	) + "\n")
	require.NoError(t, err, "append later record")
	require.NoError(t, f.Close(), "close completed transcript")

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, msgs, 4)
	assert.Equal(t, []string{
		"hello", "world", "completed later", "after partial",
	}, []string{msgs[0].Content, msgs[1].Content, msgs[2].Content, msgs[3].Content})
	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after partial completion")
	require.NotNil(t, sess)
	info, err := os.Stat(path)
	require.NoError(t, err, "stat completed transcript")
	require.NotNil(t, sess.FileSize)
	assert.Equal(t, info.Size(), *sess.FileSize)
	assert.True(t, sess.LastWriteIncremental)
}

func TestIncrementalSync_CodexZeroConsumedPartialTailRetriesAtSameMtime(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229ec"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	completeLine := testjsonl.CodexMsgJSON(
		"assistant", "arrived after partial write", syncenv.TsEarlyS5,
	)
	partialAt := len(completeLine) / 2
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open transcript for partial append")
	_, err = f.WriteString(completeLine[:partialAt])
	require.NoError(t, err, "append incomplete record")
	require.NoError(t, f.Close())
	fixedMtime := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(path, fixedMtime, fixedMtime))

	env.Engine.SyncPaths([]string{path})

	intermediate, err := env.DB.GetSessionFull(
		t.Context(), "codex:"+uuid,
	)
	require.NoError(t, err)
	require.NotNil(t, intermediate)
	require.NotNil(t, intermediate.FileSize)
	assert.Equal(t, int64(len(initial)), *intermediate.FileSize,
		"an incomplete record must not advance the committed offset")
	assert.Equal(t, 1, intermediate.MessageCount)
	assert.False(t, intermediate.LastWriteIncremental,
		"zero consumed bytes must not write an incremental update")

	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "reopen transcript to complete record")
	_, err = f.WriteString(completeLine[partialAt:] + "\n")
	require.NoError(t, err, "complete record")
	require.NoError(t, f.Close())
	require.NoError(t, os.Chtimes(path, fixedMtime, fixedMtime),
		"restore the exact mtime cached by the partial pass")

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, msgs, 2)
	assert.Equal(t, []string{"hello", "arrived after partial write"},
		[]string{msgs[0].Content, msgs[1].Content})
	final, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, final)
	require.NotNil(t, final.FileSize)
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, info.Size(), *final.FileSize)
	assert.True(t, final.LastWriteIncremental)
}

func TestIncrementalSync_CodexUnsafeStoredOffsetForcesFullReparse(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229ea"
	safePrefix := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "hello", syncenv.TsEarlyS1),
	)
	completedLine := testjsonl.CodexMsgJSON(
		"assistant", "completed record", syncenv.TsEarlyS5,
	)
	partialAt := len(completedLine) / 2
	unsafeSnapshot := safePrefix + completedLine[:partialAt]
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
		unsafeSnapshot,
	)
	env.Engine.SyncAll(t.Context(), nil)

	initial, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, initial)
	require.NotNil(t, initial.FileSize)
	assert.Equal(t, int64(len(unsafeSnapshot)), *initial.FileSize,
		"full parse records the raw snapshot size even when it ends mid-record")
	syncenv.AssertSessionMessageCount(t, env.DB, "codex:"+uuid, 1)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open unsafe snapshot for completion")
	_, err = f.WriteString(completedLine[partialAt:] + "\n")
	require.NoError(t, err, "complete stored mid-record line")
	_, err = f.WriteString(testjsonl.CodexMsgJSON(
		"assistant", "later record", "2024-01-01T10:00:06Z",
	) + "\n")
	require.NoError(t, err, "append later record")
	require.NoError(t, f.Close())

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, msgs, 3)
	assert.Equal(t, []string{"hello", "completed record", "later record"},
		[]string{msgs[0].Content, msgs[1].Content, msgs[2].Content})
	after, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.False(t, after.LastWriteIncremental,
		"unsafe stored offset must force an authoritative message replacement")
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NotNil(t, after.FileSize)
	assert.Equal(t, info.Size(), *after.FileSize)
}

func TestIncrementalSync_CodexExecAppendRetainsEvents(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"inc-cx-exec", "/tmp/proj",
			"codex_exec", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "run command", syncenv.TsEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_cmd",
			map[string]any{"cmd": "sleep 1"}, syncenv.TsEarlyS5,
		),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-20240101-inc-cx-exec.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)
	before := syncenv.FetchMessages(t, env.DB, "codex:inc-cx-exec")
	require.Len(t, before, 2)
	toolMessageID := before[1].ID

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON(
			"call_cmd", "done", "2024-01-01T10:01:00Z",
		),
	)
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append")
	require.NoError(t, f.Close())

	env.Engine.SyncPaths([]string{path})

	msgs := syncenv.FetchMessages(t, env.DB, "codex:inc-cx-exec")
	require.Len(t, msgs, 2)
	assert.Equal(t, toolMessageID, msgs[1].ID,
		"result-only append must preserve the existing tool message")
	require.Len(t, msgs[1].ToolCalls, 1)
	call := msgs[1].ToolCalls[0]
	assert.Equal(t, "exec_command", call.ToolName, "tool name")
	assert.Equal(t, "done", call.ResultContent, "result_content")
	require.Len(t, call.ResultEvents, 1)
	assert.Equal(t, "function_call_output", call.ResultEvents[0].Source)
	assert.Equal(t, "done", call.ResultEvents[0].Content)
	afterIncremental, err := env.DB.GetSessionFull(
		t.Context(), "codex:inc-cx-exec",
	)
	require.NoError(t, err)
	require.NotNil(t, afterIncremental)
	assert.True(t, afterIncremental.LastWriteIncremental)

	env.Engine.ResyncAll(t.Context(), nil)
	fullMsgs := syncenv.FetchMessages(t, env.DB, "codex:inc-cx-exec")
	require.Len(t, fullMsgs, 2)
	require.Len(t, fullMsgs[1].ToolCalls, 1)
	fullCall := fullMsgs[1].ToolCalls[0]
	assert.Equal(t, call.ResultContent, fullCall.ResultContent)
	assert.Equal(t, call.ResultContentLength, fullCall.ResultContentLength)
	assert.Equal(t, call.ResultEvents, fullCall.ResultEvents,
		"incremental and authoritative full parses must store the same events")
}

func TestIncrementalSync_CodexLateTokenCountRewritesStoredMessage(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"inc-cx-late-usage", "/tmp/proj",
			"codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.5", syncenv.TsEarlyS1),
		testjsonl.CodexMsgJSON("user", "run command", syncenv.TsEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_cmd",
			map[string]any{"cmd": "sleep 1"}, syncenv.TsEarlyS5,
		),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-20240101-inc-cx-late-usage.jsonl",
		initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	msgs := syncenv.FetchMessages(t, env.DB, "codex:inc-cx-late-usage")
	require.Len(t, msgs, 2)
	assert.Empty(t, msgs[1].TokenUsage)

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON(
			"call_cmd", "done", "2024-01-01T10:01:00Z",
		),
		testjsonl.CodexTokenCountJSON(
			"2024-01-01T10:01:00Z", 100_000, 250, 64_000,
		),
	)
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append")
	require.NoError(t, f.Close())

	env.Engine.SyncPaths([]string{path})

	msgs = syncenv.FetchMessages(t, env.DB, "codex:inc-cx-late-usage")
	require.Len(t, msgs, 2)
	assert.NotEmpty(t, msgs[1].TokenUsage)
	assert.Equal(t, 250, msgs[1].OutputTokens)
	assert.Equal(t, 100_000, msgs[1].ContextTokens)
}

func TestIncrementalSync_CodexLateTokenCountWithIndexRenameRewritesStoredMessage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj",
			"codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.5", syncenv.TsEarlyS1),
		testjsonl.CodexMsgJSON("user", "run command", syncenv.TsEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_cmd",
			map[string]any{"cmd": "sleep 1"}, syncenv.TsEarlyS5,
		),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
		initial,
	)

	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Original title","updated_at":"2024-01-01T10:00:00Z"}`+"\n",
		uuid,
	), 0o644))

	initialTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(path, initialTime, initialTime), "chtimes initial session")
	require.NoError(t, os.Chtimes(indexPath, initialTime, initialTime), "chtimes initial index")

	env.Engine.SyncAll(t.Context(), nil)

	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, msgs, 2)
	assert.Empty(t, msgs[1].TokenUsage)

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallOutputJSON(
			"call_cmd", "done", "2024-01-01T10:01:00Z",
		),
		testjsonl.CodexTokenCountJSON(
			"2024-01-01T10:01:00Z", 100_000, 250, 64_000,
		),
	)
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append")
	require.NoError(t, f.Close())

	newTime := time.Now().Add(-30 * time.Minute)
	require.NoError(t, os.Chtimes(path, newTime, newTime), "chtimes appended session")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Renamed title","updated_at":"2024-01-01T10:01:00Z"}`+"\n",
		uuid,
	), 0o644))
	require.NoError(t, os.Chtimes(indexPath, newTime.Add(time.Second), newTime.Add(time.Second)), "chtimes renamed index")

	env.Engine.SyncPaths([]string{path})

	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after rename")
	require.NotNil(t, sess, "expected Codex session to remain")
	if assert.NotNil(t, sess.SessionName, "expected renamed session_name") {
		assert.Equal(t, "Renamed title", *sess.SessionName)
	}

	msgs = syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, msgs, 2)
	assert.NotEmpty(t, msgs[1].TokenUsage)
	assert.Equal(t, 250, msgs[1].OutputTokens)
	assert.Equal(t, 100_000, msgs[1].ContextTokens)
}

// TestIncrementalSync_CodexIndexRenameBelowStoredMtimeRefreshesName covers a
// stale-title race introduced by folding the session_index.jsonl mtime into the
// incremental write's stored file_mtime. The initial parse stores a high
// effective mtime (the index mtime is newer than the transcript). A later index
// rename whose mtime is <= that stored value cannot be detected by a
// indexMtime > storedMtime gate, so the incremental path must compare the
// session name directly and fall back to a full parse, otherwise
// shouldSkipCodexFingerprint's storedMtime==effectiveMtime fast path would
// strand the stale title on every subsequent sync.
func TestIncrementalSync_CodexIndexRenameBelowStoredMtimeRefreshesName(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/tmp/proj", "codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexTurnContextJSON("gpt-5.5", syncenv.TsEarlyS1),
		testjsonl.CodexMsgJSON("user", "first", syncenv.TsEarlyS1),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
		initial,
	)

	indexPath := filepath.Join(root, "session_index.jsonl")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Original title","updated_at":"2024-01-01T10:00:00Z"}`+"\n",
		uuid,
	), 0o644))

	// The transcript is older than the index, so the initial parse stores the
	// index mtime as the effective file_mtime.
	transcriptTime := time.Now().Add(-2 * time.Hour)
	highIndexTime := time.Now().Add(-30 * time.Minute)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime), "chtimes initial session")
	require.NoError(t, os.Chtimes(indexPath, highIndexTime, highIndexTime), "chtimes initial index")

	env.Engine.SyncAll(t.Context(), nil)
	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, sess, "expected Codex session to sync")
	require.NotNil(t, sess.SessionName, "expected session_name to be imported")
	require.Equal(t, "Original title", *sess.SessionName)
	require.NotNil(t, sess.FileMtime, "expected stored file_mtime")
	require.Equal(t, highIndexTime.UnixNano(), *sess.FileMtime,
		"expected stored file_mtime to fold in the higher index mtime")

	// Append to the transcript (an incremental update) and rename the index with
	// an mtime BELOW the stored file_mtime. effectiveMtime never exceeds the
	// stored value, so only a direct session-name comparison can catch the
	// rename.
	appended := testjsonl.JoinJSONL(
		testjsonl.CodexMsgJSON("assistant", "second", syncenv.TsEarlyS5),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append")
	require.NoError(t, f.Close())

	appendTime := time.Now().Add(-90 * time.Minute)
	lowIndexTime := time.Now().Add(-45 * time.Minute)
	require.NoError(t, os.Chtimes(path, appendTime, appendTime), "chtimes appended session")
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Renamed title","updated_at":"2024-01-01T10:01:00Z"}`+"\n",
		uuid,
	), 0o644))
	require.NoError(t, os.Chtimes(indexPath, lowIndexTime, lowIndexTime), "chtimes renamed index")

	env.Engine.SyncPaths([]string{path})

	sess, err = env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err, "GetSessionFull after rename")
	require.NotNil(t, sess, "expected Codex session to remain")
	if assert.NotNil(t, sess.SessionName, "expected renamed session_name") {
		assert.Equal(t, "Renamed title", *sess.SessionName)
	}
	assert.False(t, sess.LastWriteIncremental,
		"a changed title must force an authoritative full replacement")
	// The incremental append must still have landed.
	msgs := syncenv.FetchMessages(t, env.DB, "codex:"+uuid)
	require.Len(t, msgs, 2)
}

func TestIncrementalSync_CodexSubagentAppendFallsBackToFullParse(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	childID := "019c9c96-6ee7-77c0-ba4c-380f844289d5"
	initial := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			"inc-cx-sub", "/tmp/proj",
			"codex_cli_rs", syncenv.TsEarly,
		),
		testjsonl.CodexMsgJSON("user", "run child", syncenv.TsEarlyS1),
		testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn", map[string]any{
			"agent_type": "awaiter",
			"message":    "run it",
		}, syncenv.TsEarlyS5),
		testjsonl.CodexFunctionCallOutputJSON("call_spawn", `{"agent_id":"`+childID+`","nickname":"Fennel"}`, "2024-01-01T10:01:00Z"),
	)
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "01"),
		"rollout-20240101-inc-cx-sub.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	syncenv.AssertSessionMessageCount(
		t, env.DB, "codex:inc-cx-sub", 2,
	)

	appended := testjsonl.JoinJSONL(
		testjsonl.CodexFunctionCallWithCallIDJSON("wait", "call_wait", map[string]any{
			"ids": []string{childID},
		}, "2024-01-01T10:01:06Z"),
		testjsonl.CodexFunctionCallOutputJSON("call_wait",
			"{\"status\":{\""+childID+"\":{\"completed\":\"Finished successfully\"}}}",
			"2024-01-01T10:01:07Z",
		),
	)
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	f.Close()
	require.NoError(t, err, "append")

	// SyncPaths hits the incremental Codex path first. The appended
	// wait call is an explicit full-parse fallback case and should
	// still produce the final parsed state successfully.
	env.Engine.SyncPaths([]string{path})

	syncenv.AssertSessionMessageCount(
		t, env.DB, "codex:inc-cx-sub", 3,
	)
	msgs := syncenv.FetchMessages(t, env.DB, "codex:inc-cx-sub")
	require.Len(t, msgs, 3, "messages len = %d, want 3", len(msgs))
	require.Len(t, msgs[2].ToolCalls, 1, "tool calls len = %d, want 1", len(msgs[2].ToolCalls))
	waitCall := msgs[2].ToolCalls[0]
	require.Equal(t, "wait", waitCall.ToolName, "tool name = %q, want %q", waitCall.ToolName, "wait")
	require.Len(t, waitCall.ResultEvents, 1, "result events len = %d, want 1", len(waitCall.ResultEvents))
	require.Equal(t, childID, waitCall.ResultEvents[0].AgentID, "event agent_id = %q, want %q", waitCall.ResultEvents[0].AgentID, childID)
	require.Equal(t, "Finished successfully", waitCall.ResultEvents[0].Content, "event content = %q, want %q", waitCall.ResultEvents[0].Content, "Finished successfully")
	require.Equal(t, "Finished successfully", waitCall.ResultContent, "result_content = %q, want %q", waitCall.ResultContent, "Finished successfully")
}

func TestResyncAllCancelledPreservesOriginalDB(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Seed the DB with a session via Claude JSONL.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello").
		AddClaudeAssistant(syncenv.TsEarlyS5, "world").
		String()
	env.WriteClaudeSession(
		t, "cancel-project", "cancel-sess.jsonl", content,
	)
	env.Engine.SyncAll(t.Context(), nil)

	// Verify session exists with messages.
	sess, err := env.DB.GetSession(
		t.Context(), "cancel-sess",
	)
	require.NoError(t, err, "session not found")
	require.NotNil(t, sess, "session not found")
	origCount := sess.MessageCount
	require.NotZero(t, origCount, "expected messages after initial sync")

	// Cancel the context before starting ResyncAll so
	// collectAndBatch aborts immediately.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	stats := env.Engine.ResyncAll(ctx, nil)

	require.True(t, stats.Aborted, "expected ResyncAll to report Aborted")
	assert.Equal(t, []string{"resync aborted: 0 synced, 0 failed: canceled: context canceled"}, stats.Warnings)
	assert.Equal(t, stats, env.Engine.LastSyncStats(),
		"legacy LastSyncStats must match the returned cancellation result")

	// Original DB should be preserved — session still
	// has the original data.
	sess, err = env.DB.GetSession(
		t.Context(), "cancel-sess",
	)
	require.NoError(t, err, "session lost after cancelled resync")
	require.NotNil(t, sess, "session lost after cancelled resync")
	assert.Equal(t, origCount, sess.MessageCount, "message count = %d, want %d", sess.MessageCount, origCount)
}

func TestSyncAllCancelledDoesNotUpdateLastSync(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Seed the DB with a session.
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello").
		String()
	env.WriteClaudeSession(
		t, "ls-project", "ls-sess.jsonl", content,
	)

	// Run a successful sync to set lastSync.
	env.Engine.SyncAll(t.Context(), nil)
	lastSync := env.Engine.LastSync()
	require.False(t, lastSync.IsZero(), "expected lastSync to be set")
	lastStats := env.Engine.LastSyncStats()
	require.NotZero(t, lastStats.Synced, "expected synced > 0")

	// Run a cancelled sync.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stats := env.Engine.SyncAll(ctx, nil)
	require.True(t, stats.Aborted, "expected SyncAll to report Aborted")

	// lastSync and lastSyncStats should be unchanged.
	assert.Equal(t, lastSync, env.Engine.LastSync(), "lastSync was updated by cancelled sync")
	assert.Equal(t, lastStats.Synced, env.Engine.LastSyncStats().Synced, "lastSyncStats was updated by cancelled sync")
}

func TestSyncAllSince_FiltersByMtime(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Seed the DB with two sessions.
	oldContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "old session").
		String()
	oldPath := env.WriteClaudeSession(
		t, "proj-old", "old-sess.jsonl", oldContent,
	)

	newContent := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "new session").
		String()
	newPath := env.WriteClaudeSession(
		t, "proj-new", "new-sess.jsonl", newContent,
	)

	// Backdate the old file to simulate an unchanged prior
	// session; keep the new file at its natural mtime.
	longAgo := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(oldPath, longAgo, longAgo), "chtimes old")

	// SyncAllSince with a cutoff 1 hour ago should only
	// process the new file.
	cutoff := time.Now().Add(-1 * time.Hour)
	stats := env.Engine.SyncAllSince(
		t.Context(), cutoff, nil,
	)
	assert.Equal(t, 1, stats.Synced, "synced = %d, want 1", stats.Synced)

	// Verify only the new session is in the DB.
	page, err := env.DB.ListSessions(
		t.Context(), db.SessionFilter{Limit: 10},
	)
	require.NoError(t, err, "list sessions")
	require.Len(t, page.Sessions, 1, "sessions = %d, want 1", len(page.Sessions))

	// Second call with zero cutoff syncs everything.
	stats = env.Engine.SyncAllSince(
		t.Context(), time.Time{}, nil,
	)
	// The new file is already in the DB (skip cache);
	// the old file should now be synced too.
	assert.NotZero(t, stats.Synced, "expected second sync to pick up backdated file")

	page, err = env.DB.ListSessions(
		t.Context(), db.SessionFilter{Limit: 10},
	)
	require.NoError(t, err, "list sessions")
	assert.Len(t, page.Sessions, 2, "sessions = %d, want 2", len(page.Sessions))

	_ = newPath
}

func TestSyncRootsSinceScopesDiscoveredFiles(t *testing.T) {
	t.Parallel()
	rootA := t.TempDir()
	rootB := t.TempDir()
	env := syncenv.Setup(t, WithClaudeDirs([]string{rootA, rootB}))

	contentA := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "root a").
		String()
	pathA := env.WriteSession(
		t, rootA, filepath.Join("proj-a", "root-a.jsonl"), contentA,
	)

	contentB := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "root b").
		String()
	pathB := env.WriteSession(
		t, rootB, filepath.Join("proj-b", "root-b.jsonl"), contentB,
	)

	longAgo := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(pathA, longAgo, longAgo), "chtimes root a")
	require.NoError(t, os.Chtimes(pathB, longAgo, longAgo), "chtimes root b")

	cutoff := time.Now().Add(-1 * time.Hour)
	require.NoError(t, os.Chtimes(pathB, time.Now(), time.Now()), "touch root b")

	stats := env.Engine.SyncRootsSince(
		t.Context(), []string{rootB}, cutoff, nil,
	)
	assert.Equal(t, 1, stats.TotalSessions, "total sessions")
	assert.Equal(t, 1, stats.Synced, "synced sessions")

	page, err := env.DB.ListSessions(
		t.Context(), db.SessionFilter{Limit: 10},
	)
	require.NoError(t, err, "list sessions")
	require.Len(t, page.Sessions, 1, "sessions")
	require.NotNil(t, page.Sessions[0].FirstMessage, "first message")
	assert.Equal(t, "root b", *page.Sessions[0].FirstMessage)
}

func TestSyncRootsSinceScopesOpenCodeSQLiteRoots(t *testing.T) {
	t.Parallel()
	rootA := t.TempDir()
	rootB := t.TempDir()
	env := syncenv.Setup(t, WithOpenCodeDirs([]string{rootA, rootB}))

	ocA := syncenv.CreateOpenCodeDB(t, rootA)
	ocA.AddProject(t, "proj-a", "/home/user/code/root-a")
	ocA.AddSession(t, "oc-root-a", "proj-a", 1704067200000, 1704067205000)
	ocA.AddMessage(t, "msg-a-user", "oc-root-a", "user", 1704067200000)
	ocA.AddTextPart(
		t, "part-a-user", "oc-root-a", "msg-a-user", "root a",
		1704067200000,
	)

	ocB := syncenv.CreateOpenCodeDB(t, rootB)
	ocB.AddProject(t, "proj-b", "/home/user/code/root-b")
	ocB.AddSession(t, "oc-root-b", "proj-b", 1704067200000, 1704067205000)
	ocB.AddMessage(t, "msg-b-user", "oc-root-b", "user", 1704067200000)
	ocB.AddTextPart(
		t, "part-b-user", "oc-root-b", "msg-b-user", "root b",
		1704067200000,
	)

	stats := env.Engine.SyncRootsSince(
		t.Context(), []string{rootB}, time.Time{}, nil,
	)
	assert.Equal(t, 1, stats.TotalSessions, "total sessions")
	assert.Equal(t, 1, stats.Synced, "synced sessions")

	page, err := env.DB.ListSessions(
		t.Context(), db.SessionFilter{Limit: 10},
	)
	require.NoError(t, err, "list sessions")
	require.Len(t, page.Sessions, 1, "sessions")
	require.NotNil(t, page.Sessions[0].FirstMessage, "first message")
	assert.Equal(t, "root b", *page.Sessions[0].FirstMessage)
}

func TestSyncRootsSinceDoesNotAdvanceGlobalWatermark(t *testing.T) {
	t.Parallel()
	rootA := t.TempDir()
	rootB := t.TempDir()
	env := syncenv.Setup(t, WithClaudeDirs([]string{rootA, rootB}))

	watermark := time.Now().Add(-24 * time.Hour).UTC()
	require.NoError(t, env.DB.SetSyncState(t.Context(),
		"last_sync_started_at",
		watermark.Format(time.RFC3339Nano),
	), "seed last_sync_started_at")

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "root a").
		String()
	pathA := env.WriteSession(
		t, rootA, filepath.Join("proj-a", "root-a.jsonl"), content,
	)
	fileTime := watermark.Add(time.Hour)
	require.NoError(t, os.Chtimes(pathA, fileTime, fileTime), "chtimes root a")

	env.Engine.SyncRootsSince(
		t.Context(), []string{rootB}, watermark, nil,
	)

	stats := env.Engine.SyncAllSince(
		t.Context(), env.Engine.LastSyncStartedAt(t.Context()), nil,
	)
	assert.Equal(t, 1, stats.TotalSessions, "total sessions")
	assert.Equal(t, 1, stats.Synced, "synced sessions")

	page, err := env.DB.ListSessions(
		t.Context(), db.SessionFilter{Limit: 10},
	)
	require.NoError(t, err, "list sessions")
	require.Len(t, page.Sessions, 1, "sessions")
	require.NotNil(t, page.Sessions[0].FirstMessage, "first message")
	assert.Equal(t, "root a", *page.Sessions[0].FirstMessage)
}

func TestSyncAll_PersistsStartedAndFinishedAt(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello").
		String()
	env.WriteClaudeSession(
		t, "proj", "sess.jsonl", content,
	)

	before := time.Now().UTC().Add(-1 * time.Second)
	env.Engine.SyncAll(t.Context(), nil)
	after := time.Now().UTC().Add(1 * time.Second)

	startedAt := env.Engine.LastSyncStartedAt(t.Context())
	require.False(t, startedAt.IsZero(), "LastSyncStartedAt is zero after sync")
	assert.False(t, startedAt.Before(before) || startedAt.After(after),
		"LastSyncStartedAt %v outside [%v, %v]", startedAt, before, after)

	finishedRaw, err := env.DB.GetSyncState(t.Context(),
		"last_sync_finished_at",
	)
	require.NoError(t, err, "get finish state")
	require.NotEmpty(t, finishedRaw, "last_sync_finished_at not persisted")
}

func TestResyncAllPreservesPGPushMarkerID(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello").
		AddClaudeAssistant(tsZeroS5, "hi").
		String()
	env.WriteClaudeSession(t, "proj", "sess.jsonl", content)
	env.Engine.SyncAll(t.Context(), nil)

	require.NoError(t, env.DB.SetSyncState(t.Context(), "pg_push_marker_id", "marker-123"),
		"SetSyncState pg_push_marker_id")

	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "ResyncAll aborted: %+v", stats)

	got, err := env.DB.GetSyncState(t.Context(), "pg_push_marker_id")
	require.NoError(t, err, "GetSyncState pg_push_marker_id after resync")
	assert.Equal(t, "marker-123", got)
}

func TestOpenCodeExcludedSessionsAreSkipped(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentOpenCode)

	oc := syncenv.CreateOpenCodeDB(t, env.OpencodeDir)
	oc.AddProject(t, "proj1", "/tmp/proj1")
	oc.AddSession(t, "oc-excl-sync", "proj1", 1000, 1000)
	oc.AddMessage(t, "msg-sync", "oc-excl-sync", "user", 1000)
	oc.AddTextPart(
		t, "part-sync", "oc-excl-sync", "msg-sync", "hi", 1000,
	)
	oc.AddSession(t, "oc-excl-single", "proj1", 1000, 1000)
	oc.AddMessage(
		t, "msg-single", "oc-excl-single", "user", 1000,
	)
	oc.AddTextPart(
		t, "part-single", "oc-excl-single", "msg-single",
		"hello", 1000,
	)

	env.Engine.SyncAll(t.Context(), nil)

	syncSessionID := "opencode:oc-excl-sync"
	singleSessionID := "opencode:oc-excl-single"
	syncenv.AssertSessionMessageCount(t, env.DB, syncSessionID, 1)
	syncenv.AssertSessionMessageCount(t, env.DB, singleSessionID, 1)

	// Permanently delete the session (marks it excluded).
	require.NoError(t, env.DB.DeleteSession(t.Context(), syncSessionID), "delete sync session")
	require.NoError(t, env.DB.DeleteSession(t.Context(), singleSessionID), "delete single session")

	// Bump time_updated so the parser would normally pick them up.
	oc.UpdateSessionTime(t, "oc-excl-sync", 2000)
	oc.UpdateSessionTime(t, "oc-excl-single", 2000)

	// Sync again: excluded sessions should not be counted as failures.
	stats := env.Engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 0, stats.Failed,
		"excluded OpenCode session should not count as failure")

	require.NoError(t, env.Engine.SyncSingleSession(singleSessionID),
		"SyncSingleSession on excluded OpenCode session returned error")
}

// TestSyncSingleSessionDeletedClaudeIsNoOp verifies that calling
// SyncSingleSession on permanently deleted or soft-deleted Claude sessions
// returns nil, not an error.
func TestSyncSingleSessionDeletedClaudeIsNoOp(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "hello").
		AddClaudeAssistant(tsZeroS5, "hi").
		String()

	env.WriteClaudeSession(
		t, "test-proj", "excl-single.jsonl", content,
	)
	env.WriteClaudeSession(
		t, "test-proj", "trashed-single.jsonl", content,
	)

	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "excl-single", 2)
	syncenv.AssertSessionMessageCount(t, env.DB, "trashed-single", 2)

	// Permanently delete → marks it excluded.
	err := env.DB.DeleteSession(t.Context(),
		"excl-single",
	)
	require.NoError(t, err, "DeleteSession")
	require.NoError(t, env.DB.SoftDeleteSession(t.Context(), "trashed-single"), "SoftDeleteSession")

	require.NoError(t, env.Engine.SyncSingleSession("excl-single"),
		"SyncSingleSession on excluded session returned error")
	require.NoError(t, env.Engine.SyncSingleSession("trashed-single"),
		"SyncSingleSession on trashed session returned error")
}

func TestSyncAllTrashedSessionIsSkippedAndCached(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "hello").
		AddClaudeAssistant(tsZeroS5, "hi").
		String()

	path := env.WriteClaudeSession(
		t, "test-proj", "trashed-sync.jsonl", content,
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "trashed-sync", 2)

	require.NoError(t, env.DB.SoftDeleteSession(t.Context(), "trashed-sync"), "SoftDeleteSession")
	require.NoError(t, env.DB.ResetAllMtimes(t.Context()), "ResetAllMtimes")

	updated := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "hello again with a longer prompt").
		AddClaudeAssistant(tsZeroS5, "still here with a longer reply").
		String()
	require.NoError(t, os.Remove(path), "Remove")
	dbtest.WriteTestFile(t, path, []byte(updated))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, future, future), "Chtimes")

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 0, stats.Failed, "Failed = %d, want 0 for trashed session", stats.Failed)
	require.Equal(t, 0, stats.Synced, "Synced = %d, want 0 for trashed session", stats.Synced)
	require.NotZero(t, env.Engine.SnapshotSkipCache()[path], "skip cache missing trashed session path %s", path)
}

func TestSyncAllTrashedSessionAppendUsesSkipPath(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)

	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsZero, "hello").
		AddClaudeAssistant(tsZeroS5, "hi").
		String()

	path := env.WriteClaudeSession(
		t, "test-proj", "trashed-append.jsonl", content,
	)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionMessageCount(t, env.DB, "trashed-append", 2)

	require.NoError(t, env.DB.SoftDeleteSession(t.Context(), "trashed-append"), "SoftDeleteSession")

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open append")
	_, err = f.WriteString(
		testjsonl.NewSessionBuilder().
			AddClaudeUser(syncenv.TsEarly, "new prompt").
			AddClaudeAssistant(syncenv.TsEarlyS5, "new reply").
			String(),
	)
	require.NoError(t, f.Close(), "close append")
	require.NoError(t, err, "append")

	stats := env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, 0, stats.Failed, "Failed = %d, want 0 for trashed append", stats.Failed)
	require.Equal(t, 0, stats.Synced, "Synced = %d, want 0 for trashed append", stats.Synced)
	full, err := env.DB.GetSessionFull(
		t.Context(), "trashed-append",
	)
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, full, "MessageCount = nil, want preserved count 2")
	require.Equal(t, 2, full.MessageCount, "MessageCount = %v, want preserved count 2", full)
}

func TestIncrementalSync_ClaudeClearOnlyRepairedOnAppend(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Initial sync: session opens with only a /clear command
	// envelope. Under the new parser rule, first_message is
	// empty even though UserMsgCount is 1.
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON(
			"<command-name>/clear</command-name>",
			syncenv.TsZero,
		),
	)
	path := env.WriteClaudeSession(
		t, "proj", "clear-only.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	full, err := env.DB.GetSessionFull(
		t.Context(), "clear-only",
	)
	require.NoError(t, err, "GetSessionFull after initial sync")
	if full.FirstMessage != nil {
		require.Empty(t, *full.FirstMessage, "initial FirstMessage = %q, want empty", *full.FirstMessage)
	}
	require.Equal(t, 1, full.UserMessageCount, "initial UserMessageCount = %d, want 1", full.UserMessageCount)

	// Append a real user message — incremental sync must now
	// fall back to a full parse so first_message gets populated.
	appended := testjsonl.ClaudeUserJSON(
		"Fix the login bug", syncenv.TsZeroS1,
	) + "\n"
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	f.Close()
	require.NoError(t, err, "append")

	env.Engine.SyncPaths([]string{path})

	updated, err := env.DB.GetSessionFull(
		t.Context(), "clear-only",
	)
	require.NoError(t, err, "GetSessionFull after append")
	require.NotNil(t, updated.FirstMessage,
		"FirstMessage after append = nil, want %q", "Fix the login bug")
	assert.Equal(t, "Fix the login bug", *updated.FirstMessage,
		"FirstMessage after append = %q, want %q", *updated.FirstMessage, "Fix the login bug")
	assert.Equal(t, 2, updated.UserMessageCount, "UserMessageCount after append = %d, want 2", updated.UserMessageCount)
}

func TestIncrementalSync_ClaudeIDEContextOnlyRepairedOnAppend(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	// Initial sync: Claude has only emitted injected IDE context,
	// so there is no real user prompt to use as the title.
	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON(
			"<ide_opened_file>The user opened /workspace/app/README.md.</ide_opened_file>",
			syncenv.TsZero,
		),
	)
	path := env.WriteClaudeSession(
		t, "proj", "ide-context-only.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	full, err := env.DB.GetSessionFull(
		t.Context(), "ide-context-only",
	)
	require.NoError(t, err, "GetSessionFull after initial sync")
	if full.FirstMessage != nil {
		require.Empty(t, *full.FirstMessage,
			"initial FirstMessage = %q, want empty", *full.FirstMessage)
	}
	require.Zero(t, full.UserMessageCount,
		"initial UserMessageCount = %d, want 0", full.UserMessageCount)

	// Appending the first real prompt must force a full parse so
	// first_message is derived instead of remaining permanently empty.
	appended := testjsonl.ClaudeUserJSON(
		"Explain this code", syncenv.TsZeroS1,
	) + "\n"
	f, err := os.OpenFile(
		path, os.O_APPEND|os.O_WRONLY, 0o644,
	)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append")
	require.NoError(t, f.Close(), "close")

	env.Engine.SyncPaths([]string{path})

	updated, err := env.DB.GetSessionFull(
		t.Context(), "ide-context-only",
	)
	require.NoError(t, err, "GetSessionFull after append")
	require.NotNil(t, updated.FirstMessage,
		"FirstMessage after append = nil, want %q", "Explain this code")
	assert.Equal(t, "Explain this code", *updated.FirstMessage,
		"FirstMessage after append = %q, want %q",
		*updated.FirstMessage, "Explain this code")
	assert.Equal(t, 1, updated.UserMessageCount,
		"UserMessageCount after append = %d, want 1",
		updated.UserMessageCount)
}

// A Claude session can hold an empty preview for a long time — after
// an auto-compact the new file starts with a promoted continuation
// record and can stream assistant work for hours before the next real
// prompt. Appends without a real prompt must stay on the incremental
// path so per-event work is bounded by the appended bytes, not the
// transcript size.
func TestIncrementalSync_ClaudeEmptyPreviewAppendStaysIncremental(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON(
			"This session is being continued from a previous "+
				"conversation that ran out of context.",
			syncenv.TsZero,
		),
	)
	path := env.WriteClaudeSession(
		t, "proj", "continuation-only.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	full, err := env.DB.GetSessionFull(
		t.Context(), "continuation-only",
	)
	require.NoError(t, err, "GetSessionFull after initial sync")
	require.Equal(t, 1, full.MessageCount,
		"initial MessageCount = %d, want 1", full.MessageCount)
	require.Zero(t, full.UserMessageCount,
		"initial UserMessageCount = %d, want 0", full.UserMessageCount)

	// None of these qualify as a first real prompt: injected IDE
	// context is promoted to a system row, /clear is a
	// preview-skipped command that cannot become first_message,
	// and assistant output is not a user turn.
	appended := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON(
			"<ide_opened_file>The user opened /workspace/app/README.md.</ide_opened_file>",
			syncenv.TsZeroS1,
		),
		testjsonl.ClaudeUserJSON(
			"<command-name>/clear</command-name>",
			"2024-01-01T00:00:02Z",
		),
		testjsonl.ClaudeAssistantJSON("still working", tsZeroS5),
	)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	require.NoError(t, err, "append")
	require.NoError(t, f.Close(), "close after append")

	env.Engine.SyncPaths([]string{path})

	updated, err := env.DB.GetSessionFull(
		t.Context(), "continuation-only",
	)
	require.NoError(t, err, "GetSessionFull after append")
	assert.True(t, updated.LastWriteIncremental,
		"promptless append should use the incremental write path")
	assert.Equal(t, 4, updated.MessageCount,
		"MessageCount after append = %d, want 4", updated.MessageCount)
	assert.Equal(t, 1, updated.UserMessageCount,
		"UserMessageCount after append = %d, want 1", updated.UserMessageCount)
	if updated.FirstMessage != nil {
		assert.Empty(t, *updated.FirstMessage,
			"FirstMessage after append = %q, want empty",
			*updated.FirstMessage)
	}
}

// The empty-preview repair must still fire when the first real prompt
// arrives only after earlier promptless appends were consumed
// incrementally.
func TestIncrementalSync_ClaudeEmptyPreviewRepairedOnLaterPrompt(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	initial := testjsonl.JoinJSONL(
		testjsonl.ClaudeUserJSON(
			"This session is being continued from a previous "+
				"conversation that ran out of context.",
			syncenv.TsZero,
		),
	)
	path := env.WriteClaudeSession(
		t, "proj", "continuation-late-prompt.jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	appendLine := func(line string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err, "open for append")
		_, err = f.WriteString(line + "\n")
		require.NoError(t, err, "append")
		require.NoError(t, f.Close(), "close after append")
	}

	appendLine(testjsonl.ClaudeUserJSON(
		"<ide_selection>The user selected package main.</ide_selection>",
		syncenv.TsZeroS1,
	))
	env.Engine.SyncPaths([]string{path})

	mid, err := env.DB.GetSessionFull(
		t.Context(), "continuation-late-prompt",
	)
	require.NoError(t, err, "GetSessionFull after IDE append")
	require.Equal(t, 2, mid.MessageCount,
		"MessageCount after IDE append = %d, want 2", mid.MessageCount)
	require.Zero(t, mid.UserMessageCount,
		"UserMessageCount after IDE append = %d, want 0",
		mid.UserMessageCount)

	appendLine(testjsonl.ClaudeUserJSON("Explain this code", tsZeroS5))
	env.Engine.SyncPaths([]string{path})

	updated, err := env.DB.GetSessionFull(
		t.Context(), "continuation-late-prompt",
	)
	require.NoError(t, err, "GetSessionFull after prompt append")
	require.NotNil(t, updated.FirstMessage,
		"FirstMessage after prompt append = nil, want %q",
		"Explain this code")
	assert.Equal(t, "Explain this code", *updated.FirstMessage,
		"FirstMessage after prompt append = %q, want %q",
		*updated.FirstMessage, "Explain this code")
	assert.Equal(t, 1, updated.UserMessageCount,
		"UserMessageCount after prompt append = %d, want 1",
		updated.UserMessageCount)
	assert.Equal(t, 3, updated.MessageCount,
		"MessageCount after prompt append = %d, want 3",
		updated.MessageCount)
}

// TestIncrementalSync_CodexReemittedPromptDedupedOnAppend covers
// the case where Codex re-emits the initial prompt verbatim on a
// continued turn. The duplicate is appended after the first sync,
// so the incremental parser starts past the original prompt and
// only sees the re-emitted copy. It must still recognise it as a
// duplicate via the stored first_message rather than counting it
// as a second user turn — otherwise an automated session (here a
// roborev code review) flips to UserMessageCount 2 and loses its
// is_automated classification, resurfacing in the viewer.
func TestIncrementalSync_CodexReemittedPromptDedupedOnAppend(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	uuid := "c3d4e5f6-3456-789a-bcde-f01234567890"
	prompt := "You are a code reviewer. Review the code changes shown below."

	initial := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", prompt).
		AddCodexMessage(syncenv.TsEarlyS5, "assistant", "Looks good.").
		String()
	path := env.WriteCodexSession(
		t, filepath.Join("2024", "01", "15"),
		"rollout-20240115-"+uuid+".jsonl", initial,
	)
	env.Engine.SyncAll(t.Context(), nil)

	sessionID := "codex:" + uuid
	full, err := env.DB.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err, "GetSessionFull after initial sync")
	require.Equal(t, 1, full.UserMessageCount,
		"initial UserMessageCount = %d, want 1", full.UserMessageCount)
	require.True(t, full.IsAutomated,
		"initial IsAutomated = false, want true for reviewer prompt")

	// Codex continues after an interrupted turn, re-emits the
	// same prompt verbatim, then adds a fresh assistant reply.
	appended := testjsonl.CodexMsgJSON(
		"user", "<turn_aborted>\ninterrupted", "2024-01-01T10:00:59Z",
	) + "\n" + testjsonl.CodexMsgJSON(
		"user", prompt, "2024-01-01T10:01:00Z",
	) + "\n" + testjsonl.CodexMsgJSON(
		"assistant", "Still good.", "2024-01-01T10:01:05Z",
	) + "\n"
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open for append")
	_, err = f.WriteString(appended)
	f.Close()
	require.NoError(t, err, "append")

	env.Engine.SyncPaths([]string{path})

	updated, err := env.DB.GetSessionFull(t.Context(), sessionID)
	require.NoError(t, err, "GetSessionFull after append")
	assert.Equal(t, 1, updated.UserMessageCount,
		"UserMessageCount after re-emitted prompt = %d, want 1 (duplicate must be dropped)",
		updated.UserMessageCount)
	assert.Equal(t, 3, updated.MessageCount,
		"MessageCount after append = %d, want 3 (only the assistant reply is new)",
		updated.MessageCount)
	assert.True(t, updated.IsAutomated,
		"IsAutomated after append = false, want true (dedup must preserve classification)")
}

func testStringPtrValue(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// parentSessionIDOf returns the stored parent_session_id of id, failing the
// test when the session is missing or its parent is unset.
func parentSessionIDOf(t *testing.T, env *syncenv.Env, id string) string {
	t.Helper()

	sess, err := env.DB.GetSession(t.Context(), id)
	require.NoError(t, err, "GetSession %s", id)
	require.NotNil(t, sess, "session %s must exist", id)
	require.NotNil(t, sess.ParentSessionID, "%s parent must be set", id)
	return *sess.ParentSessionID
}

// TestSyncSingleSessionIncrementalAppendLinksSpawnedChild covers the
// incremental branch of SyncSingleSessionContext: an append that introduces
// a Task tool_use together with its subagent mapping stays on the
// incremental path, and the spawn edge it stores must re-link the child in
// the same sync rather than leaving the hierarchy stale until the next bulk
// pass. The scenario is the depth-2 tree the linking fix exists for: the
// orchestrator (itself a subagent, path-derived parent = main) spawns the
// grandchild, whose path-derived parent also points at main.
func TestSyncSingleSessionIncrementalAppendLinksSpawnedChild(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	env.WriteClaudeSession(
		t, "proj-inc-link", "main-inc-link.jsonl", testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T09:00:00Z","uuid":"m1","message":{"content":"root"},"cwd":"/tmp","sessionId":"main-inc-link"}`,
		),
	)
	orchPath := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-inc-link", "main-inc-link", "subagents",
			"agent-orch.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"o1","message":{"content":"orchestrate"},"cwd":"/tmp","sessionId":"main-inc-link"}`,
		),
	)
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-inc-link", "main-inc-link", "subagents",
			"agent-kid.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:30:00Z","uuid":"k1","message":{"content":"grandchild work"},"cwd":"/tmp","sessionId":"main-inc-link"}`,
		),
	)

	env.Engine.SyncAll(t.Context(), nil)

	// Path derivation pins every flat subagent to the main session.
	require.Equal(t, "main-inc-link",
		parentSessionIDOf(t, env, "agent-kid"),
		"before the append the grandchild sits under main")

	// The stored orchestrator row id proves the append stayed on the
	// incremental path: a full replacement would delete and reinsert it.
	var orchMsgID int64
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT id FROM messages
		WHERE session_id = ? AND ordinal = 0`,
		"agent-orch",
	).Scan(&orchMsgID), "query orchestrator message id before append")

	// One append introduces the Task tool_use AND its subagent mapping,
	// so the incremental parser can link without a full parse.
	appended := testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2024-01-01T10:31:00Z","uuid":"o2","parentUuid":"o1","message":{"id":"msg_orch","content":[{"type":"tool_use","id":"toolu_inc","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:32:00Z","uuid":"o3","parentUuid":"o2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_inc","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"kid"}}`,
	) + "\n"
	f, err := os.OpenFile(orchPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err, "open orchestrator transcript for append")
	_, writeErr := f.WriteString(appended)
	f.Close()
	require.NoError(t, writeErr, "append spawn edge")

	require.NoError(t, env.Engine.SyncSingleSession("agent-orch"),
		"SyncSingleSession orchestrator")

	var gotMsgID int64
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT id FROM messages
		WHERE session_id = ? AND ordinal = 0`,
		"agent-orch",
	).Scan(&gotMsgID), "query orchestrator message id after append")
	require.Equal(t, orchMsgID, gotMsgID,
		"the append must stay on the incremental path for this test to "+
			"pin the incremental branch (a full replace reinserts rows)")

	assert.Equal(t, "agent-orch", parentSessionIDOf(t, env, "agent-kid"),
		"an incrementally appended spawn edge must re-link the child in "+
			"the same single-session sync")
}

func TestSyncChangedPathPlanIncrementalAppendLinksSpawnedChild(t *testing.T) {
	t.Parallel()
	for _, watcher := range []bool{false, true} {
		t.Run(fmt.Sprintf("watcher=%t", watcher), func(t *testing.T) {
			t.Parallel()
			syncChangedPathPlanIncrementalAppendLinksSpawnedChild(t, watcher)
		})
	}
}

func syncChangedPathPlanIncrementalAppendLinksSpawnedChild(t *testing.T, watcher bool) {
	t.Helper()
	env := syncenv.Setup(t)
	env.WriteClaudeSession(
		t, "changed-path-link", "main-changed-path.jsonl",
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T09:00:00Z","uuid":"m1","message":{"content":"root"},"cwd":"/tmp","sessionId":"main-changed-path"}`,
		),
	)
	orchestratorPath := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"changed-path-link", "main-changed-path", "subagents",
			"agent-orchestrator.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"o1","message":{"content":"orchestrate"},"cwd":"/tmp","sessionId":"main-changed-path"}`,
		),
	)
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"changed-path-link", "main-changed-path", "subagents",
			"agent-child.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:30:00Z","uuid":"c1","message":{"content":"child work"},"cwd":"/tmp","sessionId":"main-changed-path"}`,
		),
	)
	require.Equal(t, 3, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.Equal(t, "main-changed-path",
		parentSessionIDOf(t, env, "agent-child"))

	var firstMessageID int64
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT id FROM messages
		WHERE session_id = ? AND ordinal = 0`,
		"agent-orchestrator",
	).Scan(&firstMessageID))

	file, err := os.OpenFile(orchestratorPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, writeErr := file.WriteString(testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2024-01-01T10:31:00Z","uuid":"o2","parentUuid":"o1","message":{"id":"msg_orchestrator","content":[{"type":"tool_use","id":"toolu_changed_path","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:32:00Z","uuid":"o3","parentUuid":"o2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_changed_path","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"child"}}`,
	) + "\n")
	require.NoError(t, file.Close())
	require.NoError(t, writeErr)

	if watcher {
		require.NoError(t, env.Engine.SyncPathsContext(t.Context(), []string{orchestratorPath}))
	} else {
		plan, err := env.Engine.PlanChangedPathsContext(t.Context(), []string{orchestratorPath})
		require.NoError(t, err)
		result, err := env.Engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, result.Stats.Synced)
	}

	var gotFirstMessageID int64
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT id FROM messages
		WHERE session_id = ? AND ordinal = 0`,
		"agent-orchestrator",
	).Scan(&gotFirstMessageID))
	assert.Equal(t, firstMessageID, gotFirstMessageID,
		"the changed-path update must stay on the incremental append path")
	assert.Equal(t, "agent-orchestrator",
		parentSessionIDOf(t, env, "agent-child"),
		"bounded changed-path sync must link children spawned by an append")
}

func TestSyncChangedPathPlanLinkFailureQueuesDurableRepair(t *testing.T) {
	t.Parallel()
	for _, watcher := range []bool{false, true} {
		t.Run(fmt.Sprintf("watcher=%t", watcher), func(t *testing.T) {
			t.Parallel()
			syncChangedPathPlanLinkFailureQueuesDurableRepair(t, watcher)
		})
	}
}

// writeChangedPathLinkRetryFixture syncs a main session with an orchestrator
// and a child subagent, then appends a spawn edge from the orchestrator to the
// child so the next changed-path sync must relink the child.
func writeChangedPathLinkRetryFixture(t *testing.T, env *syncenv.Env) string {
	t.Helper()
	env.WriteClaudeSession(
		t, "changed-path-link-retry", "main-changed-path-retry.jsonl",
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T09:00:00Z","uuid":"m1","message":{"content":"root"},"cwd":"/tmp","sessionId":"main-changed-path-retry"}`,
		),
	)
	orchestratorPath := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"changed-path-link-retry", "main-changed-path-retry", "subagents",
			"agent-orchestrator-retry.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"o1","message":{"content":"orchestrate"},"cwd":"/tmp","sessionId":"main-changed-path-retry"}`,
		),
	)
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"changed-path-link-retry", "main-changed-path-retry", "subagents",
			"agent-child-retry.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:30:00Z","uuid":"c1","message":{"content":"child work"},"cwd":"/tmp","sessionId":"main-changed-path-retry"}`,
		),
	)
	require.Equal(t, 3, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.Equal(t, "main-changed-path-retry",
		parentSessionIDOf(t, env, "agent-child-retry"))

	file, err := os.OpenFile(orchestratorPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, writeErr := file.WriteString(testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2024-01-01T10:31:00Z","uuid":"o2","parentUuid":"o1","message":{"id":"msg_orchestrator","content":[{"type":"tool_use","id":"toolu_changed_path_retry","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:32:00Z","uuid":"o3","parentUuid":"o2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_changed_path_retry","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"child-retry"}}`,
	) + "\n")
	require.NoError(t, file.Close())
	require.NoError(t, writeErr)

	return orchestratorPath
}

func syncChangedPathPlanLinkFailureQueuesDurableRepair(t *testing.T, watcher bool) {
	t.Helper()
	env := syncenv.Setup(t)
	orchestratorPath := writeChangedPathLinkRetryFixture(t, env)

	raw, err := sql.Open("sqlite3", env.DB.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER fail_changed_path_child_link
		BEFORE UPDATE OF parent_session_id ON sessions
		WHEN NEW.id = 'agent-child-retry'
		  AND NEW.parent_session_id = 'agent-orchestrator-retry'
		BEGIN
			SELECT RAISE(FAIL, 'injected changed-path link failure');
		END`)
	require.NoError(t, err)

	if watcher {
		err = env.Engine.SyncPathsContext(t.Context(), []string{orchestratorPath})
	} else {
		var plan sync.ChangedPathPlan
		plan, err = env.Engine.PlanChangedPathsContext(t.Context(), []string{orchestratorPath})
		require.NoError(t, err)
		_, err = env.Engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
	}
	require.ErrorContains(t, err, "injected changed-path link failure")

	var queued int
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT count(*) FROM subagent_parent_repair_queue
		WHERE session_id = 'agent-orchestrator-retry'`,
	).Scan(&queued))
	require.Equal(t, 1, queued,
		"the changed spawner must remain queued after scoped linking fails")

	_, err = raw.ExecContext(t.Context(), "DROP TRIGGER fail_changed_path_child_link")
	require.NoError(t, err)
	require.NoError(t, env.DB.RepairQueuedSubagentParents())
	assert.Equal(t, "agent-orchestrator-retry",
		parentSessionIDOf(t, env, "agent-child-retry"))
}

// TestChangedPathLinkAndQueueFailureRetriesOnUnchangedPoll covers a
// changed-path batch whose scoped link and durable repair queue both fail.
// The retried sources are unchanged, so the next poll finds no session
// changes; it must still run the global link pass the failed batch owes.
func TestChangedPathLinkAndQueueFailureRetriesOnUnchangedPoll(t *testing.T) {
	t.Parallel()
	for _, watcher := range []bool{false, true} {
		t.Run(fmt.Sprintf("watcher=%t", watcher), func(t *testing.T) {
			t.Parallel()
			env := syncenv.Setup(t)
			orchestratorPath := writeChangedPathLinkRetryFixture(t, env)

			raw, err := sql.Open("sqlite3", env.DB.Path())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, raw.Close()) })
			_, err = raw.ExecContext(t.Context(), `
				CREATE TRIGGER fail_changed_path_child_link
				BEFORE UPDATE OF parent_session_id ON sessions
				WHEN NEW.id = 'agent-child-retry'
				  AND NEW.parent_session_id = 'agent-orchestrator-retry'
				BEGIN
					SELECT RAISE(FAIL, 'injected changed-path link failure');
				END`)
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), `
				CREATE TRIGGER fail_changed_path_repair_queue
				BEFORE INSERT ON subagent_parent_repair_queue
				BEGIN
					SELECT RAISE(FAIL, 'injected repair queue failure');
				END`)
			require.NoError(t, err)

			if watcher {
				err = env.Engine.SyncPathsContext(t.Context(), []string{orchestratorPath})
			} else {
				var plan sync.ChangedPathPlan
				plan, err = env.Engine.PlanChangedPathsContext(
					t.Context(), []string{orchestratorPath},
				)
				require.NoError(t, err)
				_, err = env.Engine.SyncChangedPathPlanContext(t.Context(), plan, nil)
			}
			require.ErrorContains(t, err, "injected repair queue failure")
			require.Equal(t, "main-changed-path-retry",
				parentSessionIDOf(t, env, "agent-child-retry"))

			_, err = raw.ExecContext(t.Context(), "DROP TRIGGER fail_changed_path_child_link")
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), "DROP TRIGGER fail_changed_path_repair_queue")
			require.NoError(t, err)
			require.NoError(t, env.Engine.ReconcileProviderRootsGrouped(
				t.Context(), []sync.ProviderRootsGroup{{
					Agent: parser.AgentClaude, Roots: []string{env.ClaudeDir},
				}},
			))
			assert.Equal(t, "agent-orchestrator-retry",
				parentSessionIDOf(t, env, "agent-child-retry"),
				"an unchanged poll must retry the failed changed-path link")
		})
	}
}

// TestSyncSingleSessionNewEdgeLinkFailureRetriesFromDurableQueue covers the
// inverse of edge removal: an incremental write can successfully store a new
// spawn edge and then fail while linking its child. The next explicit sync is
// fresh and does not rewrite messages, so the newly referenced child itself
// must have been queued after the write for that retry to finish the link.
func TestSyncSingleSessionNewEdgeLinkFailureRetriesFromDurableQueue(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)

	env.WriteClaudeSession(
		t, "proj-new-edge-retry", "main-new-edge-retry.jsonl",
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T09:00:00Z","uuid":"m1","message":{"content":"root"},"cwd":"/tmp","sessionId":"main-new-edge-retry"}`,
		),
	)
	orchPath := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-new-edge-retry", "main-new-edge-retry", "subagents",
			"agent-orch.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"o1","message":{"content":"orchestrate"},"cwd":"/tmp","sessionId":"main-new-edge-retry"}`,
		),
	)
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-new-edge-retry", "main-new-edge-retry", "subagents",
			"agent-kid.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:30:00Z","uuid":"k1","message":{"content":"child work"},"cwd":"/tmp","sessionId":"main-new-edge-retry"}`,
		),
	)
	env.Engine.SyncAll(t.Context(), nil)
	require.Equal(t, "main-new-edge-retry",
		parentSessionIDOf(t, env, "agent-kid"))

	appended := testjsonl.JoinJSONL(
		`{"type":"assistant","timestamp":"2024-01-01T10:31:00Z","uuid":"o2","parentUuid":"o1","message":{"id":"msg_orch","content":[{"type":"tool_use","id":"toolu_retry","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:32:00Z","uuid":"o3","parentUuid":"o2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_retry","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"kid"}}`,
	) + "\n"
	f, err := os.OpenFile(orchPath, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, writeErr := f.WriteString(appended)
	closeErr := f.Close()
	require.NoError(t, writeErr)
	require.NoError(t, closeErr)

	raw, err := sql.Open("sqlite3", env.DB.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER fail_new_child_parent_link
		BEFORE UPDATE OF parent_session_id ON sessions
		WHEN NEW.id = 'agent-kid'
		  AND NEW.parent_session_id = 'agent-orch'
		BEGIN
			SELECT RAISE(FAIL, 'injected new child link failure');
		END`)
	require.NoError(t, err)

	firstErr := env.Engine.SyncSingleSession("agent-orch")
	require.ErrorContains(t, firstErr, "injected new child link failure")
	assert.Equal(t, "main-new-edge-retry",
		parentSessionIDOf(t, env, "agent-kid"))
	var edgeCount int
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT count(*) FROM tool_calls
		WHERE session_id = 'agent-orch'
		  AND subagent_session_id = 'agent-kid'`,
	).Scan(&edgeCount))
	require.Equal(t, 1, edgeCount,
		"the first sync must persist the new edge before linking fails")
	var queuedRepairs int
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT count(*) FROM subagent_parent_repair_queue
		WHERE session_id = 'agent-kid'`,
	).Scan(&queuedRepairs))
	require.Equal(t, 1, queuedRepairs,
		"the new child must remain durably queued after linking fails")

	_, err = raw.ExecContext(t.Context(), "DROP TRIGGER fail_new_child_parent_link")
	require.NoError(t, err)
	require.NoError(t, env.Engine.SyncSingleSession("agent-orch"),
		"freshness retry must consume the durable new-child repair")
	assert.Equal(t, "agent-orch", parentSessionIDOf(t, env, "agent-kid"))
}

// TestSyncSingleSessionRewriteRemovingEdgeRelinksFormerChild covers the
// pre-write child capture in SyncSingleSessionContext: a full rewrite that
// REMOVES a spawn edge cascades the tool_calls row away, so the scoped
// linker can no longer discover the former child through post-write edges.
// The child must still be re-resolved — here to the remaining spawner —
// in the same sync instead of keeping the deleted edge's stale parent.
func TestSyncSingleSessionRewriteRemovingEdgeRelinksFormerChild(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	env.WriteClaudeSession(
		t, "proj-edge-rm", "main-edge-rm.jsonl", testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T09:00:00Z","uuid":"m1","message":{"content":"root"},"cwd":"/tmp","sessionId":"main-edge-rm"}`,
		),
	)
	// Both orchestrators claim the grandchild; orcha starts earlier, so
	// the chronological resolution links the child under orcha.
	orchaInitial := testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"a1","message":{"content":"orchestrate a"},"cwd":"/tmp","sessionId":"main-edge-rm"}`,
		`{"type":"assistant","timestamp":"2024-01-01T10:01:00Z","uuid":"a2","parentUuid":"a1","message":{"id":"msg_a","content":[{"type":"tool_use","id":"toolu_a","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
		`{"type":"user","timestamp":"2024-01-01T10:02:00Z","uuid":"a3","parentUuid":"a2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_a","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"kid"}}`,
	)
	orchaPath := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-edge-rm", "main-edge-rm", "subagents",
			"agent-orcha.jsonl",
		),
		orchaInitial,
	)
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-edge-rm", "main-edge-rm", "subagents",
			"agent-orchb.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T11:00:00Z","uuid":"b1","message":{"content":"orchestrate b"},"cwd":"/tmp","sessionId":"main-edge-rm"}`,
			`{"type":"assistant","timestamp":"2024-01-01T11:01:00Z","uuid":"b2","parentUuid":"b1","message":{"id":"msg_b","content":[{"type":"tool_use","id":"toolu_b","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
			`{"type":"user","timestamp":"2024-01-01T11:02:00Z","uuid":"b3","parentUuid":"b2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_b","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"kid"}}`,
		),
	)
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-edge-rm", "main-edge-rm", "subagents",
			"agent-kid.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T11:30:00Z","uuid":"k1","message":{"content":"grandchild work"},"cwd":"/tmp","sessionId":"main-edge-rm"}`,
		),
	)

	env.Engine.SyncAll(t.Context(), nil)

	require.Equal(t, "agent-orcha",
		parentSessionIDOf(t, env, "agent-kid"),
		"the earliest-started spawner wins while both edges exist")

	// Rewrite orcha WITHOUT its spawn edge (same first message, so its
	// start time is unchanged; the shrunk file forces a full replace,
	// which cascades the toolu_a edge away).
	require.NoError(t, os.WriteFile(orchaPath, []byte(testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"a1","message":{"content":"orchestrate a"},"cwd":"/tmp","sessionId":"main-edge-rm"}`,
	)+"\n"), 0o644), "rewrite orcha without the spawn edge")

	require.NoError(t, env.Engine.SyncSingleSession("agent-orcha"),
		"SyncSingleSession rewritten orchestrator")

	assert.Equal(t, "agent-orchb", parentSessionIDOf(t, env, "agent-kid"),
		"removing orcha's edge must re-resolve its former child to the "+
			"remaining spawner in the same sync, not leave the stale parent")
}

func setupSingleSessionParentRepairRetry(
	t *testing.T,
) (*syncenv.Env, string) {
	t.Helper()

	env := syncenv.Setup(t)

	env.WriteClaudeSession(
		t, "proj-repair-retry", "main-repair-retry.jsonl",
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T09:00:00Z","uuid":"m1","message":{"content":"root"},"cwd":"/tmp","sessionId":"main-repair-retry"}`,
		),
	)
	orchaPath := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-repair-retry", "main-repair-retry", "subagents",
			"agent-orcha.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"a1","message":{"content":"orchestrate a"},"cwd":"/tmp","sessionId":"main-repair-retry"}`,
			`{"type":"assistant","timestamp":"2024-01-01T10:01:00Z","uuid":"a2","parentUuid":"a1","message":{"id":"msg_a","content":[{"type":"tool_use","id":"toolu_a","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
			`{"type":"user","timestamp":"2024-01-01T10:02:00Z","uuid":"a3","parentUuid":"a2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_a","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"kid"}}`,
		),
	)
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-repair-retry", "main-repair-retry", "subagents",
			"agent-orchb.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T11:00:00Z","uuid":"b1","message":{"content":"orchestrate b"},"cwd":"/tmp","sessionId":"main-repair-retry"}`,
			`{"type":"assistant","timestamp":"2024-01-01T11:01:00Z","uuid":"b2","parentUuid":"b1","message":{"id":"msg_b","content":[{"type":"tool_use","id":"toolu_b","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
			`{"type":"user","timestamp":"2024-01-01T11:02:00Z","uuid":"b3","parentUuid":"b2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_b","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"kid"}}`,
		),
	)
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-repair-retry", "main-repair-retry", "subagents",
			"agent-kid.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T11:30:00Z","uuid":"k1","message":{"content":"grandchild work"},"cwd":"/tmp","sessionId":"main-repair-retry"}`,
		),
	)

	env.Engine.SyncAll(t.Context(), nil)
	var initialEdges int
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT count(*) FROM tool_calls WHERE subagent_session_id = 'agent-kid'`,
	).Scan(&initialEdges))
	require.Equal(t, 2, initialEdges, "test setup requires both spawn edges")
	require.Equal(t, "agent-orcha", parentSessionIDOf(t, env, "agent-kid"))
	require.NoError(t, os.WriteFile(orchaPath, []byte(testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"a1","message":{"content":"orchestrate a"},"cwd":"/tmp","sessionId":"main-repair-retry"}`,
	)+"\n"), 0o644), "rewrite orcha without the spawn edge")
	return env, orchaPath
}

func TestSyncSingleSessionWriteFailureStillRepairsFormerChild(t *testing.T) {
	t.Parallel()
	env, _ := setupSingleSessionParentRepairRetry(t)
	raw, err := sql.Open("sqlite3", env.DB.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), fmt.Sprintf(`
		CREATE TRIGGER fail_parent_repair_write_completion
		BEFORE UPDATE OF data_version ON sessions
		WHEN NEW.id = 'agent-orcha' AND NEW.data_version = %d
		BEGIN
			SELECT RAISE(FAIL, 'injected post-replacement failure');
		END`, db.CurrentDataVersion()))
	require.NoError(t, err)

	syncErr := env.Engine.SyncSingleSession("agent-orcha")

	require.ErrorContains(t, syncErr, "injected post-replacement failure")
	assert.Equal(t, "agent-orcha", parentSessionIDOf(t, env, "agent-kid"),
		"rolling back the Claude write must preserve the original spawn edge")
}

func TestSyncSingleSessionRepairFailurePersistsFormerChildForRetry(t *testing.T) {
	t.Parallel()
	env, _ := setupSingleSessionParentRepairRetry(t)
	raw, err := sql.Open("sqlite3", env.DB.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER fail_parent_repair
		BEFORE UPDATE OF parent_session_id ON sessions
		WHEN NEW.id = 'agent-kid'
		BEGIN
			SELECT RAISE(FAIL, 'injected parent repair failure');
		END`)
	require.NoError(t, err)

	firstErr := env.Engine.SyncSingleSession("agent-orcha")

	require.ErrorContains(t, firstErr, "injected parent repair failure")
	assert.Equal(t, "agent-orcha", parentSessionIDOf(t, env, "agent-kid"))
	var edgeCount int
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT count(*) FROM tool_calls
		WHERE session_id = 'agent-orcha'
		  AND subagent_session_id = 'agent-kid'`,
	).Scan(&edgeCount), "count removed edge")
	assert.Zero(t, edgeCount, "the first sync must remove the spawn edge")

	_, err = raw.ExecContext(t.Context(), "DROP TRIGGER fail_parent_repair")
	require.NoError(t, err)
	require.NoError(t, env.Engine.SyncSingleSession("agent-orcha"),
		"retry must consume the durable repair queue")
	assert.Equal(t, "agent-orchb", parentSessionIDOf(t, env, "agent-kid"),
		"retry must repair a child no longer discoverable from the removed edge")
}

// TestSyncSingleSessionPreWriteReadFailurePreservesEdges pins the fail-closed
// boundary before a full rewrite. The rewritten spawner transcript is about to
// remove its sole spawn edge; if any pre-write archive read fails, the engine
// must return before an exclusion or replacement can erase the evidence needed
// to repair the hierarchy.
func TestSyncSingleSessionPreWriteReadFailurePreservesEdges(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)

	env.WriteClaudeSession(
		t, "proj-capture-fail", "main-capture-fail.jsonl",
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T09:00:00Z","uuid":"m1","message":{"content":"root"},"cwd":"/tmp","sessionId":"main-capture-fail"}`,
		),
	)
	spawnerPath := env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-capture-fail", "main-capture-fail", "subagents",
			"agent-spawner.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"s1","message":{"content":"orchestrate"},"cwd":"/tmp","sessionId":"main-capture-fail"}`,
			`{"type":"assistant","timestamp":"2024-01-01T10:01:00Z","uuid":"s2","parentUuid":"s1","message":{"id":"msg_spawner","content":[{"type":"tool_use","id":"toolu_spawn","name":"Agent","input":{"description":"d","subagent_type":"Explore","prompt":"p"}}],"usage":{"input_tokens":1,"output_tokens":1},"stop_reason":"tool_use"}}`,
			`{"type":"user","timestamp":"2024-01-01T10:02:00Z","uuid":"s3","parentUuid":"s2","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_spawn","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"kid"}}`,
		),
	)
	env.WriteSession(
		t, env.ClaudeDir,
		filepath.Join(
			"proj-capture-fail", "main-capture-fail", "subagents",
			"agent-kid.jsonl",
		),
		testjsonl.JoinJSONL(
			`{"type":"user","timestamp":"2024-01-01T10:30:00Z","uuid":"k1","message":{"content":"child work"},"cwd":"/tmp","sessionId":"main-capture-fail"}`,
		),
	)

	env.Engine.SyncAll(t.Context(), nil)

	var edgeCount int
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT count(*) FROM tool_calls
		WHERE session_id = ? AND subagent_session_id = ?`,
		"agent-spawner", "agent-kid",
	).Scan(&edgeCount), "count initial spawn edge")
	require.Equal(t, 1, edgeCount, "test setup requires one spawn edge")

	// A successful full rewrite would cascade the existing tool call away.
	require.NoError(t, os.WriteFile(spawnerPath, []byte(testjsonl.JoinJSONL(
		`{"type":"user","timestamp":"2024-01-01T10:00:00Z","uuid":"s1","message":{"content":"orchestrate"},"cwd":"/tmp","sessionId":"main-capture-fail"}`,
	)+"\n"), 0o644), "rewrite spawner without edge")

	require.NoError(t, env.DB.CloseConnections(t.Context()), "close database connections")
	syncErr := env.Engine.SyncSingleSession("agent-spawner")
	require.NoError(t, env.DB.Reopen(), "reopen database")
	require.ErrorContains(t, syncErr, "database is closed")

	spawner, err := env.DB.GetSession(t.Context(), "agent-spawner")
	require.NoError(t, err, "get spawner after failed sync")
	assert.NotNil(t, spawner, "failed capture must not delete the spawner")
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(), `
		SELECT count(*) FROM tool_calls
		WHERE session_id = ? AND subagent_session_id = ?`,
		"agent-spawner", "agent-kid",
	).Scan(&edgeCount), "count spawn edge after failed sync")
	assert.Equal(t, 1, edgeCount,
		"failed capture must not remove the sole spawn edge")
}

// A successful Claude write stamps a provider_freshness stat digest, so a
// fresh engine (daemon restart or a one-shot CLI sync) skips the unchanged
// transcript on its first pass without content-hashing it.
func TestSyncAllPersistsClaudeStatDigestAcrossEngineRestart(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "digest me", "/workspace/api").
		String()
	path := env.WriteClaudeSession(
		t, "-workspace-api", "digest-sess.jsonl", content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	digest, ok, err := env.DB.GetProviderStatHash(
		t.Context(), parser.AgentClaude, path,
	)
	require.NoError(t, err)
	require.True(t, ok,
		"successful write must stamp a provider_freshness digest")
	require.NotZero(t, digest)

	restarted := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine: "local",
	})
	t.Cleanup(restarted.Close)
	stats := restarted.SyncAll(t.Context(), nil)
	assert.Equal(t, 0, stats.Synced,
		"fresh engine must skip the unchanged transcript")
}

// A path-rewritten (remote import) engine must not stamp stat digests for
// content-authority providers (Claude, Codex family): each import
// materializes a fresh physical file whose mtime is copied from the
// remote and whose ctime comes from the import clock, so a same-stat
// different-content re-download can collide with a stored digest inside
// one coarse filesystem timestamp tick and skip a real rewrite. With no
// digest row, the content hash always arbitrates remote freshness.
func TestPathRewriterEngineDoesNotStampCodexStatDigest(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	database := dbtest.OpenTestDB(t)
	root := filepath.Join(t.TempDir(), "sessions")
	const (
		uuid       = "019eb791-cf7d-75c1-8439-9ed74c1229f7"
		remoteRoot = "/home/test/.codex/sessions"
	)
	relPath := filepath.Join(
		"2024", "01", "01",
		"rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	path := filepath.Join(root, relPath)
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/tmp/proj", "codex_cli_rs").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "remote request").
		String()
	dbtest.WriteTestFile(t, path, []byte(content))

	logicalPath := "host:" + filepath.ToSlash(
		filepath.Join(remoteRoot, relPath),
	)
	rewriter := func(p string) string {
		rel, relErr := filepath.Rel(root, p)
		if relErr == nil && !strings.HasPrefix(rel, "..") {
			return "host:" + filepath.ToSlash(filepath.Join(remoteRoot, rel))
		}
		return "host:" + filepath.ToSlash(p)
	}
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
		Machine:   "host", IDPrefix: "host~", PathRewriter: rewriter,
		Ephemeral: true,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)

	for _, key := range []string{logicalPath, path} {
		_, ok, err := database.GetProviderStatHash(
			t.Context(), parser.AgentCodex, key,
		)
		require.NoError(t, err)
		assert.False(t, ok,
			"a path-rewritten import must not stamp a stat digest under "+
				"%q: materialized stats cannot prove a re-download "+
				"unchanged, only the content hash can", key)
	}
}

// A Claude row that predates the stat-digest side-table (no
// provider_freshness row) is confirmed unchanged by the content-verified
// single-session skip. That skip must backfill the digest so the next
// fresh process can skip on stats alone; without the stamp the row would
// pay a full content hash on every restart forever, since a skip never
// writes and only writes stamped the digest.
func TestRestartedEngineBackfillsClaudeStatDigestOnVerifiedSkip(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "backfill me", "/workspace/api").
		String()
	path := env.WriteClaudeSession(
		t, "-workspace-api", "backfill-sess.jsonl", content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, env.DB.DeleteProviderStatHash(
		t.Context(), parser.AgentClaude, path,
	), "simulate a row written before the digest side-table existed")

	restarted := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentClaude: {env.ClaudeDir},
		},
		Machine: "local",
	})
	t.Cleanup(restarted.Close)
	stats := restarted.SyncAll(t.Context(), nil)
	require.Equal(t, 0, stats.Synced,
		"unchanged transcript must skip, not rewrite")

	digest, ok, err := env.DB.GetProviderStatHash(
		t.Context(), parser.AgentClaude, path,
	)
	require.NoError(t, err)
	assert.True(t, ok,
		"a content-verified unchanged skip must backfill the digest; "+
			"without it every restart re-hashes the transcript")
	assert.NotZero(t, digest)
}

// A Codex row without a provider_freshness digest returns through the
// validated cache-skip or DB-fingerprint skip, both of which verify the
// current content hash against the stored row. Those skips must backfill
// the digest so pre-digest archives stop content-hashing on every fresh
// process.
func TestRestartedEngineBackfillsCodexStatDigestOnConfirmedSkip(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e4"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "backfill my digest").
		String()
	path := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
		content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, env.DB.DeleteProviderStatHash(
		t.Context(), parser.AgentCodex, path,
	), "simulate a row written before the digest side-table existed")

	restarted := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexDir},
		},
		Machine: "local",
	})
	t.Cleanup(restarted.Close)
	stats := restarted.SyncAll(t.Context(), nil)
	require.Equal(t, 0, stats.Synced,
		"unchanged rollout must skip, not rewrite")

	digest, ok, err := env.DB.GetProviderStatHash(
		t.Context(), parser.AgentCodex, path,
	)
	require.NoError(t, err)
	assert.True(t, ok,
		"a DB-confirmed unchanged skip must backfill the digest; "+
			"without it every restart re-hashes the rollout")
	assert.NotZero(t, digest)
}

// A session_index.jsonl touch (any title change elsewhere) breaks every
// rollout's stored digest at once. Rollouts whose own title did not change
// are confirmed unchanged by the fingerprint-path skips, which must
// refresh the stored digest to fold the new index stat; otherwise the
// whole archive re-hashes after every restart until something rewrites it.
func TestRestartedEngineCodexIndexTouchRefreshesStoredDigest(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e5"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "keep my title").
		String()
	path := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
		content,
	)
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	indexContent := fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Stable title","updated_at":"2026-06-11T17:34:20Z"}`+"\n",
		uuid,
	)
	require.NoError(t, os.WriteFile(indexPath, indexContent, 0o644))
	transcriptTime := time.Now().Add(-3 * time.Hour)
	indexTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime))
	require.NoError(t, os.Chtimes(indexPath, indexTime, indexTime))

	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	staleDigest, ok, err := env.DB.GetProviderStatHash(
		t.Context(), parser.AgentCodex, path,
	)
	require.NoError(t, err)
	require.True(t, ok)

	// Same index content, newer mtime: another session's rename would look
	// like this to a rollout whose own title is unchanged.
	touchedTime := time.Now().Add(-1 * time.Hour)
	require.NoError(t, os.WriteFile(indexPath, indexContent, 0o644))
	require.NoError(t, os.Chtimes(indexPath, touchedTime, touchedTime))

	restarted := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexDir},
		},
		Machine: "local",
	})
	t.Cleanup(restarted.Close)
	stats := restarted.SyncAll(t.Context(), nil)
	require.Equal(t, 0, stats.Synced,
		"an index touch without a title change must not rewrite the rollout")

	refreshed, ok, err := env.DB.GetProviderStatHash(
		t.Context(), parser.AgentCodex, path,
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.NotEqual(t, staleDigest, refreshed,
		"the confirmed-unchanged skip must refresh the digest to the new "+
			"index stat; a stale digest re-hashes the archive every restart")
}

// A successful transcript write must not stamp a stat digest when its title
// index could not be read. The session remains useful without title metadata,
// but the next pass must retry the index rather than trust unchecked state.
func TestSyncAllCodexUnreadableIndexDoesNotPersistStatDigest(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permissions are required to force an index read error")
	}

	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e7"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/workspace/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "sync without title metadata").
		String()
	path := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
		content,
	)
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	indexContent := fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Unchecked title","updated_at":"2026-06-11T17:34:20Z"}`+"\n",
		uuid,
	)
	require.NoError(t, os.WriteFile(indexPath, indexContent, 0o600))
	require.NoError(t, os.Chmod(indexPath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(indexPath, 0o600) })
	if f, openErr := os.Open(indexPath); openErr == nil {
		_ = f.Close()
		require.NoError(t, os.Chmod(indexPath, 0o600))
		t.Skip("test process can read mode-000 files")
	}

	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	_, ok, err := env.DB.GetProviderStatHash(
		t.Context(), parser.AgentCodex, path,
	)
	require.NoError(t, err)
	assert.False(t, ok,
		"a write with unchecked title metadata must not persist a digest")
}

// A transient session_index.jsonl read failure must not earn the new stat
// digest. The rollout content hash can still prove the transcript unchanged,
// but it cannot prove the stored title current. Persisting the unreadable
// index's digest would let the next fresh engine skip the title check forever.
func TestRestartedEngineCodexIndexReadFailureDoesNotRefreshStoredDigest(
	t *testing.T,
) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Unix file permissions are required to force an index read error")
	}

	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e6"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/workspace/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "do not lose my title").
		String()
	path := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
		content,
	)
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	indexContent := fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Original title","updated_at":"2026-06-11T17:34:20Z"}`+"\n",
		uuid,
	)
	require.NoError(t, os.WriteFile(indexPath, indexContent, 0o600))
	transcriptTime := time.Now().Add(-3 * time.Hour)
	indexTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime))
	require.NoError(t, os.Chtimes(indexPath, indexTime, indexTime))

	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	storedDigest, ok, err := env.DB.GetProviderStatHash(
		t.Context(), parser.AgentCodex, path,
	)
	require.NoError(t, err)
	require.True(t, ok)

	// A rename or unrelated index update advances the stat tuple, but a
	// transient permission failure prevents the title map from being checked.
	require.NoError(t, os.Chtimes(
		indexPath, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour),
	))
	require.NoError(t, os.Chmod(indexPath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(indexPath, 0o600) })
	if f, openErr := os.Open(indexPath); openErr == nil {
		_ = f.Close()
		require.NoError(t, os.Chmod(indexPath, 0o600))
		t.Skip("test process can read mode-000 files")
	}

	restarted := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexDir},
		},
		Machine: "local",
	})
	t.Cleanup(restarted.Close)
	stats := restarted.SyncAll(t.Context(), nil)
	require.Equal(t, 0, stats.Synced,
		"an unreadable title index does not change transcript content")

	digestAfterFailure, ok, err := env.DB.GetProviderStatHash(
		t.Context(), parser.AgentCodex, path,
	)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, storedDigest, digestAfterFailure,
		"an unreadable title index must not stamp its new stat digest")
}

// The Codex stat digest folds session_index.jsonl, so a title rename can
// never hide behind a warm digest match across an engine restart: the
// index change breaks the digest and the rename is picked up.
func TestRestartedEngineCodexIndexRenameNotMaskedByStatDigest(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	codexDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(codexDir, 0o755))
	env := syncenv.Setup(t, WithCodexDirs([]string{codexDir}))

	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e3"
	content := testjsonl.NewSessionBuilder().
		AddCodexMeta(syncenv.TsEarly, uuid, "/home/user/code/api", "user").
		AddCodexMessage(syncenv.TsEarlyS1, "user", "Rename me later").
		String()
	path := env.WriteCodexSession(
		t,
		filepath.Join("2026", "06", "11"),
		"rollout-2026-06-11T12-44-06-"+uuid+".jsonl",
		content,
	)
	indexPath := filepath.Join(root, parser.CodexSessionIndexFilename)
	indexLine := func(title string) []byte {
		return fmt.Appendf(nil,
			`{"id":"%s","thread_name":"%s","updated_at":"2026-06-11T17:34:20Z"}`+"\n",
			uuid, title,
		)
	}
	require.NoError(t, os.WriteFile(indexPath, indexLine("Original title"), 0o644))
	transcriptTime := time.Now().Add(-3 * time.Hour)
	indexTime := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(path, transcriptTime, transcriptTime))
	require.NoError(t, os.Chtimes(indexPath, indexTime, indexTime))

	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	digest, ok, err := env.DB.GetProviderStatHash(
		t.Context(), parser.AgentCodex, path,
	)
	require.NoError(t, err)
	require.True(t, ok,
		"successful write must stamp a provider_freshness digest")
	require.NotZero(t, digest)

	restarted := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentCodex: {codexDir},
		},
		Machine: "local",
	})
	t.Cleanup(restarted.Close)

	renamedTime := time.Now().Add(-1 * time.Hour)
	require.NoError(t, os.WriteFile(indexPath, indexLine("Renamed title"), 0o644))
	require.NoError(t, os.Chtimes(indexPath, renamedTime, renamedTime))

	require.Equal(t, 1, restarted.SyncAll(t.Context(), nil).Synced,
		"index rename must defeat the persisted digest")
	sess, err := env.DB.GetSessionFull(t.Context(), "codex:"+uuid)
	require.NoError(t, err)
	require.NotNil(t, sess)
	if assert.NotNil(t, sess.SessionName) {
		assert.Equal(t, "Renamed title", *sess.SessionName)
	}
}

// A stored Claude session the current parser no longer derives from its
// transcript (e.g. a fork branch an older parser split out) makes the
// path map to multiple DB sessions, so GetSessionForIncremental declines
// and every append full-parses the whole file, forever — re-parsing can
// never re-emit the stale ID. A complete full parse must mark such rows
// source-missing so the incremental path recovers. A later parse that re-emits
// the ID clears that source state.
func TestSyncAllMarksStaleClaudeForkSourceMissing(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello there", "/workspace/api").
		String()
	path := env.WriteClaudeSession(
		t, "-workspace-api", "main-sess.jsonl", content,
	)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	staleID := "main-sess-11111111-2222-4333-8444-555555555555"
	parentID := "main-sess"
	result, err := env.DB.WriteSessionBatch([]db.SessionBatchWrite{{
		Session: db.Session{
			ID:               staleID,
			Project:          "api",
			Machine:          "local",
			Agent:            "claude",
			ParentSessionID:  &parentID,
			RelationshipType: "fork",
			FilePath:         &path,
		},
	}})
	require.NoError(t, err, "seed stale fork row")
	require.Equal(t, 1, result.WrittenSessions, "seed stale fork row")
	// Zero data_version mirrors fork rows written before data-version
	// stamping existed.
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), staleID, 0))
	// Real fork rows carry a source-ownership baseline from earlier
	// discovery passes; the tombstone requires that deletion authority.
	require.NoError(t, env.DB.BaselineActiveSessionSourcePaths(
		t.Context(), "local",
		[]db.SessionSourcePath{{Agent: "claude", FilePath: path}},
	))

	appendLine := func(line string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err, "open transcript for append")
		_, writeErr := f.WriteString(line + "\n")
		f.Close()
		require.NoError(t, writeErr, "append transcript line")
	}

	// The stale sibling forces this append onto the full-parse path; the
	// complete parse no longer emits the fork ID and must tombstone it.
	appendLine(testjsonl.ClaudeAssistantJSON(
		[]map[string]any{{"type": "text", "text": "first append"}},
		syncenv.TsEarlyS1,
	))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	var deletedAt, sourceMissingAt sql.NullString
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(),
		`SELECT deleted_at, source_missing_at FROM sessions WHERE id = ?`,
		staleID,
	).Scan(&deletedAt, &sourceMissingAt), "query stale fork row")
	assert.False(t, deletedAt.Valid)
	assert.True(t, sourceMissingAt.Valid)

	// With the transcript mapping to a single active session again, the
	// next append stays on the incremental path instead of re-parsing
	// the whole file.
	appendLine(testjsonl.ClaudeAssistantJSON(
		[]map[string]any{{"type": "text", "text": "second append"}},
		syncenv.TsEarlyS5,
	))
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

	var lastWriteIncremental bool
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(),
		`SELECT last_write_incremental FROM sessions WHERE id = ?`,
		"main-sess",
	).Scan(&lastWriteIncremental), "query incremental marker")
	assert.True(t, lastWriteIncremental,
		"append after tombstone should take the incremental path")
}

func TestSyncAllRetriesStaleClaudeForkCleanupAfterEstablishingBaseline(
	t *testing.T,
) {
	t.Parallel()
	env := syncenv.Setup(t)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "hello there", "/workspace/api").
		String()
	path := env.WriteClaudeSession(
		t, "-workspace-api", "upgrade-sess.jsonl", content,
	)

	staleID := "upgrade-sess-11111111-2222-4333-8444-555555555555"
	parentID := "upgrade-sess"
	require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
		ID:               staleID,
		Project:          "api",
		Machine:          "local",
		Agent:            "claude",
		ParentSessionID:  &parentID,
		RelationshipType: "fork",
		FilePath:         &path,
	}))
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), staleID, 0))

	// An archive created before source baselines existed cannot authorize
	// deletion on its first upgrade parse. That pass writes the current primary
	// row and establishes the baseline needed by the next pass.
	first := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, first.Failed)
	stale, err := env.DB.GetSessionFull(t.Context(), staleID)
	require.NoError(t, err)
	require.NotNil(t, stale)
	assert.Nil(t, stale.DeletedAt,
		"the first pass must preserve a fork without deletion authority")

	// The unchanged primary row must not hide the still-active stale fork.
	second := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, second.Failed)
	stale, err = env.DB.GetSessionFull(t.Context(), staleID)
	require.NoError(t, err)
	syncfixture.AssertSourceMissingState(t, stale)
}

func TestSyncAllTombstonesStaleClaudeForkAfterZeroResultParse(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	original := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"orig-1111","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"orig-1111","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	pureReplay := strings.Join([]string{
		`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"fork-2222","sessionKind":"bg","message":{"content":"first question"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"fork-2222","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
	}, "\n") + "\n"
	env.WriteClaudeSession(t, "project", "orig-1111.jsonl", original)
	forkPath := env.WriteClaudeSession(
		t, "project", "fork-2222.jsonl", pureReplay,
	)

	legacyForkID := "fork-2222-11111111-2222-4333-8444-555555555555"
	parentID := "fork-2222"
	result, err := env.DB.WriteSessionBatch([]db.SessionBatchWrite{{
		Session: db.Session{
			ID:               legacyForkID,
			Project:          "project",
			Machine:          "local",
			Agent:            "claude",
			ParentSessionID:  &parentID,
			RelationshipType: "fork",
			FilePath:         &forkPath,
		},
	}})
	require.NoError(t, err, "seed legacy fork row")
	require.Equal(t, 1, result.WrittenSessions, "seed legacy fork row")
	require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), legacyForkID, 0))
	require.NoError(t, env.DB.BaselineActiveSessionSourcePaths(
		t.Context(), "local",
		[]db.SessionSourcePath{{Agent: "claude", FilePath: forkPath}},
	))

	stats := env.Engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, stats.Synced,
		"the original session should sync while the replay is excluded")

	var deletedAt, sourceMissingAt sql.NullString
	require.NoError(t, env.DB.Reader().QueryRow(t.Context(),
		`SELECT deleted_at, source_missing_at FROM sessions WHERE id = ?`,
		legacyForkID,
	).Scan(&deletedAt, &sourceMissingAt), "query legacy fork row")
	assert.False(t, deletedAt.Valid)
	assert.True(t, sourceMissingAt.Valid)

	steady := env.Engine.SyncAll(t.Context(), nil)
	require.Zero(t, steady.Failed)
	assert.Equal(t, 2, steady.Skipped,
		"the unchanged original and rowless replay should both use source freshness")
}

func TestSyncEntryPointsEmitForZeroResultClaudeForkTombstone(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		run  func(*testing.T, *syncenv.Env, context.Context) sync.SyncStats
	}{
		{
			name: "SyncAll",
			run: func(_ *testing.T, env *syncenv.Env, ctx context.Context) sync.SyncStats {
				return env.Engine.SyncAll(ctx, nil)
			},
		},
		{
			name: "SyncAllSince",
			run: func(_ *testing.T, env *syncenv.Env, ctx context.Context) sync.SyncStats {
				return env.Engine.SyncAllSince(ctx, time.Time{}, nil)
			},
		},
		{
			name: "SyncRootsSince",
			run: func(_ *testing.T, env *syncenv.Env, ctx context.Context) sync.SyncStats {
				return env.Engine.SyncRootsSince(
					ctx, []string{env.ClaudeDir}, time.Time{}, nil,
				)
			},
		},
		{
			name: "ReconcileWatchRoots",
			run: func(t *testing.T, env *syncenv.Env, ctx context.Context) sync.SyncStats {
				t.Helper()
				stats, _, err := env.Engine.ReconcileWatchRootsWithStats(
					ctx, []string{env.ClaudeDir}, false, nil,
				)
				require.NoError(t, err)
				assert.Zero(t, env.Engine.LastReconciliationResult().Metrics.GlobalLinkPasses,
					"source-missing metadata must not request global parent linking")
				return stats
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			emitter := &syncfixture.Emitter{}
			env := syncenv.Setup(t, WithEmitter(emitter))
			original := strings.Join([]string{
				`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"notify-original","message":{"content":"first question"}}`,
				`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"notify-original","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
			}, "\n") + "\n"
			pureReplay := strings.Join([]string{
				`{"type":"user","uuid":"u1","parentUuid":null,"timestamp":"2026-01-01T10:00:00Z","sessionId":"notify-replay","sessionKind":"bg","message":{"content":"first question"}}`,
				`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-01-01T10:00:05Z","sessionId":"notify-replay","sessionKind":"bg","message":{"id":"msg_01","content":[{"type":"text","text":"first answer"}]}}`,
			}, "\n") + "\n"
			env.WriteClaudeSession(
				t, "project", "notify-original.jsonl", original,
			)
			forkPath := env.WriteClaudeSession(
				t, "project", "notify-replay.jsonl", pureReplay,
			)
			require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
			emitter.Reset()

			parentID := "notify-replay"
			staleID := parentID + "-11111111-2222-4333-8444-555555555555"
			require.NoError(t, env.DB.UpsertSession(t.Context(), db.Session{
				ID:               staleID,
				Project:          "project",
				Machine:          "local",
				Agent:            "claude",
				ParentSessionID:  &parentID,
				RelationshipType: "fork",
				FilePath:         &forkPath,
			}))
			require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), staleID, 0))
			require.NoError(t, env.DB.BaselineActiveSessionSourcePaths(
				t.Context(), "local",
				[]db.SessionSourcePath{{Agent: "claude", FilePath: forkPath}},
			))

			stats := tt.run(t, env, t.Context())
			assert.Zero(t, stats.Synced,
				"the replay tombstone must not count as an ordinary sync write")
			assert.Equal(t, []string{"sessions"}, emitter.Scopes(),
				"a member-only tombstone must notify connected clients")
			stale, err := env.DB.GetSessionFull(t.Context(), staleID)
			require.NoError(t, err)
			syncfixture.AssertSourceMissingState(t, stale)
		})
	}
}

func TestSyncAllPreservesUnprovenClaudeMissingRows(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name             string
		relationshipType string
		dataVersion      int
	}{
		{
			name:             "current fork",
			relationshipType: "fork",
			dataVersion:      db.CurrentDataVersion(),
		},
		{
			name:             "stale root",
			relationshipType: "root",
			dataVersion:      0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			env := syncenv.Setup(t)
			content := testjsonl.NewSessionBuilder().
				AddClaudeUser(syncenv.TsEarly, "hello there", "/workspace/api").
				String()
			path := env.WriteClaudeSession(
				t, "-workspace-api", "main-sess.jsonl", content,
			)
			require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

			missingID := "missing-session"
			parentID := "main-sess"
			result, err := env.DB.WriteSessionBatch([]db.SessionBatchWrite{{
				Session: db.Session{
					ID:               missingID,
					Project:          "api",
					Machine:          "local",
					Agent:            "claude",
					ParentSessionID:  &parentID,
					RelationshipType: tt.relationshipType,
					FilePath:         &path,
				},
			}})
			require.NoError(t, err, "seed missing row")
			require.Equal(t, 1, result.WrittenSessions, "seed missing row")
			require.NoError(t, env.DB.SetSessionDataVersion(t.Context(), missingID, tt.dataVersion))
			require.NoError(t, env.DB.BaselineActiveSessionSourcePaths(
				t.Context(), "local",
				[]db.SessionSourcePath{{Agent: "claude", FilePath: path}},
			))

			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			require.NoError(t, err, "open transcript for append")
			_, writeErr := f.WriteString(testjsonl.ClaudeAssistantJSON(
				[]map[string]any{{"type": "text", "text": "append"}},
				syncenv.TsEarlyS1,
			) + "\n")
			require.NoError(t, f.Close(), "close transcript")
			require.NoError(t, writeErr, "append transcript line")
			require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)

			var deletedAt, cause sql.NullString
			require.NoError(t, env.DB.Reader().QueryRow(t.Context(),
				`SELECT deleted_at, deletion_cause FROM sessions WHERE id = ?`,
				missingID,
			).Scan(&deletedAt, &cause), "query preserved row")
			assert.False(t, deletedAt.Valid,
				"missing row without both legacy and fork evidence must survive")
			assert.False(t, cause.Valid, "preserved row must not gain a cause")
		})
	}
}

func TestResyncAllPreservesFrictionDigests(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "Hello").
		AddClaudeAssistant(syncenv.TsEarlyS5, "Hi there!").
		String()
	env.WriteClaudeSession(t, "test-proj", "friction-test.jsonl", content)
	env.Engine.SyncAll(t.Context(), nil)
	before, err := env.DB.FrictionSubjectsForDate(t.Context(), "2024-01-01", time.UTC, false)
	require.NoError(t, err)
	require.Len(t, before, 1, "fixture session must be eligible before the digest")
	assert.Equal(t, "friction-test", before[0].SubjectID)

	require.NoError(t, env.DB.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: "2024-01-01", Timezone: "UTC", RulesVersion: "friction-v1",
		BuiltAt: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), Revision: 1,
		SnapshotJSON: []byte("{}"), SummaryJSON: []byte("{}\n"),
		Markdown: []byte("# Friction Log — 2024-01-01\n"), MarkdownSHA256: "x", RunID: "r",
	}, []frictiondb.FrictionDigestSubject{{SubjectID: "friction-test", Date: "2024-01-01", SubjectKind: friction.SubjectSession}}, nil))

	stats := env.Engine.ResyncAll(t.Context(), nil)
	require.NotZero(t, stats.Synced)

	got, err := env.DB.GetFrictionDigest(t.Context(), "2024-01-01")
	require.NoError(t, err)
	require.NotNil(t, got, "digest must survive a full resync")
	assert.Equal(t, "# Friction Log — 2024-01-01\n", string(got.Markdown))
	subjects, err := env.DB.FrictionSubjectsForDate(t.Context(), "2024-01-01", time.UTC, false)
	require.NoError(t, err)
	assert.Empty(t, subjects, "membership survives, so the session is not re-reviewed")
}

func TestResyncAllUsageOnlyDropsFrictionDigestText(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	content := testjsonl.NewSessionBuilder().
		AddClaudeUser(syncenv.TsEarly, "private prompt").
		AddClaudeAssistant(syncenv.TsEarlyS5, "private reply").
		String()
	env.WriteClaudeSession(t, "test-proj", "friction-private.jsonl", content)
	require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
	require.NoError(t, env.DB.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
		Date: "2024-01-01", Timezone: "UTC", RulesVersion: "friction-v1",
		BuiltAt: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), Revision: 1,
		SnapshotJSON: []byte(`{"prompt":"private prompt"}`), SummaryJSON: []byte("{}"),
		Markdown: []byte("private reply"), MarkdownSHA256: "x", RunID: "r",
	}, nil, nil))

	env.Engine.Close()
	env.DB.SetArchiveContent(config.ArchiveContentUsage)
	usageEngine := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {env.ClaudeDir}},
		Machine:   "local", ArchiveContent: config.ArchiveContentUsage,
	})
	t.Cleanup(usageEngine.Close)
	stats := usageEngine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "resync aborted: %v", stats.Warnings)
	got, err := env.DB.GetFrictionDigest(t.Context(), "2024-01-01")
	require.NoError(t, err)
	assert.Nil(t, got, "usage-only archive must not retain digest text")
}

func TestImageTextSurvivesFullResync(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"full", "transcripts"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			env := syncenv.SetupAgent(t, parser.AgentClaude)
			ctx := t.Context()
			env.WriteClaudeSession(t, "test-proj", "present.jsonl", testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, "hello").AddClaudeAssistant(syncenv.TsEarlyS5, "answer").String())
			require.Equal(t, 1, env.Engine.SyncAll(ctx, nil).Synced)
			content := `![image](data:image/png;base64,AAEC)`
			message := db.Message{SessionID: "orphan-image", Role: "user", Content: content}
			hash := db.MarkdownAssetImages(content)[0].SHA256
			if mode == "full" {
				content = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
				message = db.Message{SessionID: "orphan-image", Role: "assistant", Content: "answer", ToolCalls: []db.ToolCall{{ToolName: "Read", ResultContent: content}}}
				hash = db.RetainedToolResultImages(content)[0].SHA256
			}
			require.NoError(t, env.DB.UpsertSession(ctx, db.Session{ID: "orphan-image", Project: "demo", Agent: "claude", MessageCount: 1}))
			require.NoError(t, env.DB.InsertMessages(ctx, []db.Message{message}))
			identity, err := ocr.NewIdentity("test", "model", "revision")
			require.NoError(t, err)
			require.NoError(t, env.DB.BackfillImageTextOccurrences(ctx))
			require.NoError(t, env.DB.SaveImageText(ctx, hash, identity, "invoice 42", false))
			engine := env.Engine
			if mode == "transcripts" {
				env.Engine.Close()
				env.DB.SetArchiveContent(config.ArchiveContentTranscripts)
				engine = sync.NewEngine(ctx, env.DB, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {env.ClaudeDir}}, Machine: "local", ArchiveContent: config.ArchiveContentTranscripts})
				t.Cleanup(engine.Close)
			}
			stats := engine.ResyncAll(ctx, nil)
			require.False(t, stats.Aborted, "%v", stats.Warnings)
			require.Empty(t, stats.Warnings)
			var count int
			require.NoError(t, env.DB.Reader().QueryRow(ctx, `SELECT count(*) FROM image_text_cache WHERE text='invoice 42'`).Scan(&count))
			require.Equal(t, 1, count)
			after, err := env.DB.Search(ctx, db.SearchFilter{Query: "invoice"})
			require.NoError(t, err)
			require.Len(t, after.Results, 1)
			require.Equal(t, "orphan-image", after.Results[0].SessionID)
		})
	}
}

func TestFullResyncKeepsSavedImagesUnderDrop(t *testing.T) {
	t.Parallel()
	env := syncenv.SetupAgent(t, parser.AgentClaude)
	ctx := t.Context()
	env.WriteClaudeSession(t, "test-proj", "present.jsonl", testjsonl.NewSessionBuilder().AddClaudeUser(syncenv.TsEarly, "hello").AddClaudeAssistant(syncenv.TsEarlyS5, "answer").String())
	require.Equal(t, 1, env.Engine.SyncAll(ctx, nil).Synced)

	const key = "AKIA" + "7QHWN2DKR4FYPLJM"
	prompt := "![image](data:image/png;base64,AAEC)\n\nmy key is " + key
	require.NoError(t, env.DB.UpsertSession(ctx, db.Session{ID: "orphan-image", Project: "demo", Agent: "claude", MessageCount: 1}))
	require.NoError(t, env.DB.InsertMessages(ctx, []db.Message{{SessionID: "orphan-image", Role: "user", Content: prompt}}))

	env.Engine.Close()
	env.DB.SetToolResultImages(config.ToolResultImagesDrop)
	engine := sync.NewEngine(ctx, env.DB, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {env.ClaudeDir}},
		Machine:   "local", ToolResultImages: config.ToolResultImagesDrop,
	})
	t.Cleanup(engine.Close)
	stats := engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)

	messages, err := env.DB.GetAllMessages(ctx, "orphan-image")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, prompt, messages[0].Content)

	// A later signal recompute must locate findings in the saved text.
	require.NoError(t, engine.BackfillSignalComputer()(ctx, "orphan-image"))
	findings, err := env.DB.SessionSecretFindings(ctx, "orphan-image")
	require.NoError(t, err)
	require.Len(t, findings, 1)
	assert.Equal(t, key, prompt[findings[0].MatchStart:findings[0].MatchEnd])
}

func TestIncrementalAppendRetentionUnderHeldLease(t *testing.T) {
	t.Parallel()
	smallStart := testjsonl.ClaudeUserJSON("start", syncenv.TsZero)
	splitLines := append([]string(nil),
		claudeSplitShapes["cumulative_text"].lines...,
	)
	splitLines[0] = strings.ReplaceAll(
		splitLines[0], "context", strings.Repeat("x", 600<<10),
	)

	for _, tt := range []struct {
		name              string
		capacity          int64
		initial           []string
		append            []string
		sessionID         string
		wantNoFullParse   bool
		checkLeaseRelease bool
		sidecarSize       int64
		priorSidecar      bool
		wantPressure      bool
	}{
		{
			name: "persisted output", capacity: 2 << 20, initial: []string{smallStart},
			sessionID: "sidecar", sidecarSize: 600 << 10, wantPressure: true,
			checkLeaseRelease: true,
		},
		{
			name: "prior persisted output", capacity: 2 << 20, initial: []string{smallStart},
			append: []string{testjsonl.ClaudeUserJSON("next", tsZeroS5)}, sessionID: "prior", sidecarSize: 600 << 10, priorSidecar: true,
		},
		{
			name: "oversized persisted output", capacity: 128 << 20, initial: []string{smallStart},
			sessionID: "oversized", sidecarSize: 40 << 20,
		},
		{
			name:              "split suffix",
			capacity:          2 << 20,
			initial:           splitLines[:3],
			append:            splitLines[3:],
			sessionID:         "split",
			wantNoFullParse:   true,
			checkLeaseRelease: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			counter := &claudeFullParseCounter{inner: claudeSplitFactory(t)}
			env, dir := newClaudeSplitTestEnv(
				t, counter, config.ArchiveContentFull,
			)
			sync.SetParseRetentionCapacity(env.Engine, tt.capacity)
			path := filepath.Join(dir, "proj", tt.sessionID+".jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			if tt.sidecarSize > 0 {
				sidecar := filepath.Join(dir, "proj", tt.sessionID, "tool-results", "output.txt")
				require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
				f, err := os.Create(sidecar)
				require.NoError(t, err)
				require.NoError(t, f.Truncate(tt.sidecarSize))
				require.NoError(t, f.Close())
				line := fmt.Sprintf(`{"type":"user","timestamp":"2024-01-01T10:00:03Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"<persisted-output>"}]},"toolUseResult":{"persistedOutputPath":%q}}`, sidecar)
				if tt.priorSidecar {
					tt.initial = append(tt.initial, line)
				} else {
					tt.append = []string{line}
				}
			}
			require.NoError(t, os.WriteFile(path, []byte(strings.Join(tt.initial, "\n")+"\n"), 0o644))
			require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
			counter.full.Store(0)

			syncAppendWhileRetentionIsHeld(
				t, env.Engine, path, strings.Join(tt.append, "\n")+"\n",
				tt.wantPressure, tt.checkLeaseRelease,
			)
			if tt.wantNoFullParse {
				assert.Zero(t, counter.full.Load(),
					"finishing the split response must not re-parse the transcript")
				msgs := syncenv.FetchMessages(t, env.DB, tt.sessionID)
				require.Len(t, msgs, 2)
				assert.Equal(t, "Hello world", msgs[1].Content)
			}
		})
	}
}

func syncAppendWhileRetentionIsHeld(
	t *testing.T, engine *sync.Engine, path, appended string,
	wantPressure, checkLeaseRelease bool,
) {
	t.Helper()
	release, err := sync.HoldParseRetention(t.Context(), engine, 1)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	completed := false
	started := false
	t.Cleanup(func() {
		cancel()
		release()
		if started && !completed {
			<-done
		}
	})
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(appended)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	started = true
	go func() { done <- engine.SyncPathsContext(ctx, []string{path}) }()
	select {
	case <-sync.ParseRetentionPressure(engine):
		require.True(t, wantPressure,
			"an admitted append waited for the held retention lease")
		release()
		err = <-done
		completed = true
		require.NoError(t, err)
	case err = <-done:
		completed = true
		require.False(t, wantPressure,
			"a prefix rebuild should wait for the held retention lease")
		require.NoError(t, err)
	}
	if checkLeaseRelease {
		release()
		cancelled, cancelNow := context.WithCancel(t.Context())
		cancelNow()
		releaseAll, err := sync.HoldParseRetention(cancelled, engine, -1)
		require.NoError(t, err, "the append lease must be released after sync")
		releaseAll()
	}
}

func TestIncrementalSync_CodexImportedTurnSurvivesRestart(t *testing.T) {
	for _, tc := range []struct{ name, prompt string }{
		{"imported continuation", "This session is being continued from a previous conversation"},
		{"imported wrapper", "<system-reminder>context</system-reminder>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := syncenv.SetupAgent(t, parser.AgentCodex)
			initial := testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON("preview-restart", "/tmp/proj", "codex_cli_rs", syncenv.TsEarly),
				`{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-1"}}`,
				testjsonl.CodexMsgJSON("user", "<command-name>/model</command-name>", syncenv.TsEarlyS1),
				`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"external-import-turn-1"}}`,
			)
			path := env.WriteCodexSession(t, filepath.Join("2024", "01", "01"), "rollout-20240101-preview-restart.jsonl", initial)
			require.Equal(t, 1, env.Engine.SyncAll(t.Context(), nil).Synced)
			appendText := func(value string) {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
				require.NoError(t, err)
				_, err = f.WriteString(value)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
			appendText(testjsonl.JoinJSONL(`{"type":"event_msg","payload":{"type":"task_started","turn_id":"external-import-turn-2"}}`))
			env.Engine.SyncPaths([]string{path})
			before, err := env.DB.GetSessionFull(t.Context(), "codex:preview-restart")
			require.NoError(t, err)
			require.NotNil(t, before)
			assert.True(t, before.LastWriteIncremental)
			assert.Nil(t, before.FirstMessage)
			env.Engine.Close()
			restarted := sync.NewEngine(t.Context(), env.DB, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {env.CodexDir}}, Machine: "local"})
			t.Cleanup(restarted.Close)
			appendText(testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("user", tc.prompt, syncenv.TsEarlyS5)))
			restarted.SyncPaths([]string{path})
			after, err := env.DB.GetSessionFull(t.Context(), "codex:preview-restart")
			require.NoError(t, err)
			require.NotNil(t, after)
			assert.Nil(t, after.FirstMessage)
			assert.True(t, after.LastWriteIncremental)
			assert.Equal(t, 2, after.UserMessageCount)
		})
	}
}

func TestClaudeRewindPins(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"all", "single", "rebuild", "retained only"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			env := syncenv.SetupAgent(t, parser.AgentClaude)
			base := testjsonl.NewSessionBuilder().
				AddClaudeUserWithUUID("2024-01-01T00:00:00Z", "start", "u1", "").
				AddClaudeAssistantWithUUID("2024-01-01T00:00:01Z", "early reply", "a1", "u1").
				AddClaudeUserWithUUID("2024-01-01T00:00:02Z", "go left", "u2", "a1").
				AddRaw(`{"type":"assistant","timestamp":"2024-01-01T00:00:03Z","uuid":"a2","parentUuid":"u2","message":{"content":[{"type":"tool_use","id":"task","name":"Task","input":{"prompt":"inspect"}}]}}`).
				AddRaw(`{"type":"user","timestamp":"2024-01-01T00:00:03Z","uuid":"r2","parentUuid":"a2","message":{"content":[{"type":"tool_result","tool_use_id":"task","content":"done"}]},"toolUseResult":{"status":"completed","agentId":"child"}}`)
			env.WriteSession(t, env.ClaudeDir, filepath.Join("proj", "s1", "subagents", "agent-child.jsonl"), testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID(syncenv.TsEarly, "inspect", "s1").AddClaudeAssistant(syncenv.TsEarlyS5, "done").String())
			env.WriteClaudeSession(t, "proj", "s1.jsonl", base.String())
			require.Zero(t, env.Engine.SyncAll(ctx, nil).Failed)
			old := syncenv.FetchMessages(t, env.DB, "s1")
			require.Len(t, old, 4)
			require.Len(t, old[3].ToolCalls, 1)
			require.Equal(t, "agent-child", old[3].ToolCalls[0].SubagentSessionID)
			_, err := env.DB.PinMessage(ctx, "s1", old[1].ID, new("keep"))
			require.NoError(t, err)
			if mode != "retained only" {
				_, err = env.DB.PinMessage(ctx, "s1", old[3].ID, new("my note"))
				require.NoError(t, err)
			}
			base.AddClaudeUserWithUUID("2024-01-01T00:00:04Z", "go right", "u3", "a1").
				AddClaudeAssistantWithUUID("2024-01-01T00:00:05Z", "other reply", "a3", "u3")
			syncFile := func() {
				t.Helper()
				env.WriteClaudeSession(t, "proj", "s1.jsonl", base.String())
				switch mode {
				case "rebuild":
					stats := env.Engine.ResyncAll(ctx, nil)
					require.False(t, stats.Aborted, "%+v", stats)
				case "single":
					require.NoError(t, env.Engine.SyncSingleSession("s1"))
				default:
					require.Zero(t, env.Engine.SyncAll(ctx, nil).Failed)
				}
			}
			syncFile()
			live := syncenv.FetchMessages(t, env.DB, "s1")
			trash, err := env.DB.ListTrashedSessions(ctx)
			require.NoError(t, err)
			pins, err := env.DB.ListPinnedMessages(ctx, "s1", "")
			require.NoError(t, err)
			require.Len(t, live, 4)
			assert.Equal(t, "other reply", live[3].Content)
			require.Len(t, pins, 1)
			assert.Equal(t, 1, pins[0].Ordinal)
			assert.Equal(t, new("keep"), pins[0].Note)
			if mode == "retained only" {
				assert.Empty(t, trash)
				return
			}
			require.Len(t, trash, 1)
			saved := syncenv.FetchMessages(t, env.DB, trash[0].ID)
			require.Len(t, saved, len(old))
			require.Len(t, saved[3].ToolCalls, 1)
			assert.Empty(t, saved[3].ToolCalls[0].SubagentSessionID)
			child, err := env.DB.GetSession(ctx, "agent-child")
			require.NoError(t, err)
			require.NotNil(t, child)
			assert.NotEqual(t, &trash[0].ID, child.ParentSessionID)
			for i, m := range old {
				assert.Equal(t, m.Content, saved[i].Content)
			}
			pins, err = env.DB.ListPinnedMessages(ctx, trash[0].ID, "")
			require.NoError(t, err)
			require.Len(t, pins, 2)
			notes := map[int]string{}
			for _, pin := range pins {
				require.NotNil(t, pin.Note)
				notes[pin.Ordinal] = *pin.Note
			}
			assert.Equal(t, map[int]string{1: "keep", 3: "my note"}, notes)
			if mode == "rebuild" {
				base.AddClaudeUserWithUUID("2024-01-01T00:00:06Z", "continue", "u4", "a3")
				syncFile()
				assert.Len(t, syncenv.FetchMessages(t, env.DB, "s1"), 5)
				after, err := env.DB.ListTrashedSessions(ctx)
				require.NoError(t, err)
				require.Len(t, after, 1)
				assert.Equal(t, trash[0].ID, after[0].ID)
			}
		})
	}
}

func TestIncrementalSync_ClaudeRewindMarker(t *testing.T) {
	t.Parallel()
	env := syncenv.Setup(t)
	initial := testjsonl.JoinJSONL(
		`{"type":"user","uuid":"first","parentUuid":null,"timestamp":"2026-06-01T00:00:00Z","message":{"content":"discard"}}`,
		`{"type":"user","uuid":"next","parentUuid":null,"timestamp":"2026-06-01T00:00:01Z","message":{"content":"replacement"}}`,
	)
	const marker = `{"type":"last-prompt","leafUuid":"00000000-0000-0000-0000-000000000000","explicit":true}`
	path := env.WriteClaudeSession(t, "proj", "rewind.jsonl", initial)
	env.Engine.SyncAll(t.Context(), nil)
	syncenv.AssertSessionState(t, env.DB, "rewind", func(s *db.Session) { assert.Equal(t, 2, s.UserMessageCount) })
	appendClaudeSplitLines(t, path, marker)
	env.Engine.SyncPaths([]string{path})
	syncenv.AssertSessionState(t, env.DB, "rewind", func(s *db.Session) { assert.Equal(t, 1, s.UserMessageCount) })
}
