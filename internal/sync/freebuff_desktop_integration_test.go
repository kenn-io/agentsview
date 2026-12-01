package sync

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// freebuffDesktopSyncTestSchema mirrors the columns the parser reads from a real
// project store. Producer columns the parser does not read are left out on
// purpose: it must not depend on them.
const freebuffDesktopSyncTestSchema = `
	CREATE TABLE projects (
		id TEXT PRIMARY KEY,
		root_path TEXT NOT NULL,
		default_branch TEXT NOT NULL DEFAULT 'main',
		created_at INTEGER NOT NULL
	);
	CREATE TABLE threads (
		id TEXT PRIMARY KEY,
		project_id TEXT NOT NULL,
		project_path TEXT NOT NULL,
		title TEXT NOT NULL DEFAULT 'New thread',
		status TEXT NOT NULL DEFAULT 'open',
		model TEXT,
		branch TEXT,
		last_turn_finished_at INTEGER,
		last_turn_outcome TEXT,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		harness_state TEXT
	);
	CREATE TABLE messages (
		seq INTEGER PRIMARY KEY AUTOINCREMENT,
		thread_id TEXT NOT NULL,
		role TEXT NOT NULL,
		parts_json TEXT NOT NULL DEFAULT '[]',
		attachments_json TEXT NOT NULL DEFAULT '[]',
		metrics_json TEXT NOT NULL DEFAULT '{}',
		ts INTEGER NOT NULL
	);
	CREATE INDEX idx_messages_thread ON messages (thread_id, seq);
`

// freebuffDesktopSyncTestTS is an epoch-millisecond value, the unit the store
// writes.
const freebuffDesktopSyncTestTS = int64(1_789_093_626_487)

// writeSyncFreebuffDesktopStore creates <projectsRoot>/<slug>/desktop-v2.db
// holding threads, and returns the projects root and the store path. The store
// is written as a plain file rather than a WAL store, which the parser accepts
// and the engine treats identically for freshness.
func writeSyncFreebuffDesktopStore(
	t *testing.T, projectsRoot, slug string, threads ...syncFreebuffDesktopThread,
) string {
	t.Helper()
	projectDir := filepath.Join(projectsRoot, slug)
	require.NoError(t, os.MkdirAll(projectDir, 0o755))
	dbPath := filepath.Join(projectDir, parser.FreebuffDesktopDBName)
	database, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	mustExecProcessProviderSQL(t, database, freebuffDesktopSyncTestSchema)
	for _, thread := range threads {
		rootPath := "/workspace/demo"
		if thread.rootPath != "" {
			rootPath = thread.rootPath
		}
		updatedAt := freebuffDesktopSyncTestTS
		if thread.updatedAt != 0 {
			updatedAt = thread.updatedAt
		}
		mustExecProcessProviderSQL(t, database, `
			INSERT OR REPLACE INTO projects (id, root_path, created_at)
			VALUES ('project-1', ?, ?)
		`, rootPath, freebuffDesktopSyncTestTS)
		mustExecProcessProviderSQL(t, database, `
			INSERT OR REPLACE INTO threads (
				id, project_id, project_path, title, status, model, branch,
				last_turn_finished_at, last_turn_outcome, created_at,
				updated_at, harness_state
			) VALUES (?, 'project-1', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, thread.id, rootPath, thread.title, thread.status, thread.model,
			thread.branch, thread.lastTurnFinished, thread.outcome,
			freebuffDesktopSyncTestTS, updatedAt,
			thread.harnessState)
		for _, message := range thread.messages {
			mustExecProcessProviderSQL(t, database, `
				INSERT INTO messages (
					thread_id, role, parts_json, attachments_json,
					metrics_json, ts
				) VALUES (?, ?, ?, '[]', ?, ?)
			`, thread.id, message.role, message.parts, message.metrics,
				message.ts)
		}
	}
	return dbPath
}

type syncFreebuffDesktopThread struct {
	id               string
	title            string
	status           string
	model            string
	branch           string
	outcome          string
	harnessState     string
	lastTurnFinished int64
	// updatedAt overrides the fixture's shared thread stamp; a zero value
	// keeps every store on freebuffDesktopSyncTestTS.
	updatedAt int64
	rootPath  string
	messages  []syncFreebuffDesktopMessage
}

type syncFreebuffDesktopMessage struct {
	role    string
	parts   string
	metrics string
	ts      int64
}

func syncFreebuffDesktopTurn(
	text string, input, cached, output int64, incomplete bool, ts int64,
) syncFreebuffDesktopMessage {
	incompleteField := `"usageIncomplete":0`
	if incomplete {
		incompleteField = `"usageIncomplete":1`
	}
	return syncFreebuffDesktopMessage{
		role:  "assistant",
		parts: `[{"kind":"text","text":"` + text + `"}]`,
		metrics: fmt.Sprintf(
			`{"context":{"usedTokens":64799,"windowTokens":1000000},`+
				`"usage":{"inputTokens":%d,"cachedInputTokens":%d,`+
				`"outputTokens":%d},"costUsd":0,%s}`,
			input, cached, output, incompleteField,
		),
		ts: ts,
	}
}

// syncFreebuffDesktopFixture is the store shape most tests here use: one thread
// with a user prompt and two billed turns, the second of which the app could
// not attribute.
func syncFreebuffDesktopFixtureThread(id string) syncFreebuffDesktopThread {
	return syncFreebuffDesktopThread{
		id: id, title: "Desktop thread", status: "closed",
		model:   "z-ai/glm-5.3-flash",
		branch:  "main",
		outcome: "completed",
		harnessState: `{"sessionState":{"mainAgentState":` +
			`{"agentType":"freebuff-desktop-thread-local-v3"},` +
			`"fileContext":{"agentTemplates":{` +
			`"freebuff-desktop-thread-local-v3":{"model":"z-ai/glm-5.3-flash"}}}}}`,
		messages: []syncFreebuffDesktopMessage{
			{
				role:  "user",
				parts: `[{"kind":"text","text":"Inspect the auth flow."}]`,
				ts:    freebuffDesktopSyncTestTS,
			},
			syncFreebuffDesktopTurn(
				"first", 4_000, 3_000, 120, false, freebuffDesktopSyncTestTS+1,
			),
			syncFreebuffDesktopTurn(
				"second", 900_000, 890_000, 40, true, freebuffDesktopSyncTestTS+2,
			),
		},
	}
}

// TestSyncFreebuffDesktopThroughTheDedicatedProviderPass proves a real store
// reaches the archive through the dedicated DB-backed sync phase, which is the
// pass every other DB-backed agent uses. Freebuff Desktop's provider root is
// the projects directory, so the engine expands it into the per-project store
// itself.
func TestSyncFreebuffDesktopThroughTheDedicatedProviderPass(t *testing.T) {
	projectsRoot := t.TempDir()
	dbPath := writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a",
		syncFreebuffDesktopFixtureThread("thread-001"),
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)

	require.True(t, processFileUsesProvider(parser.AgentFreebuffDesktop),
		"the dedicated pass streams this agent, so the file phase must not "+
			"rediscover it")
	discovered, failures := engine.discoverProviderSources(t.Context(), nil, nil)
	require.Zero(t, failures)
	for _, file := range discovered {
		assert.NotEqual(t, parser.AgentFreebuffDesktop, file.Agent,
			"the file phase must leave this agent to the dedicated pass")
	}
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	session, err := database.GetSession(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, string(parser.AgentFreebuffDesktop), session.Agent)
	assert.Equal(t, "devbox", session.Machine)
	assert.Equal(t, 3, session.MessageCount)
	assert.Equal(t, 1, session.UserMessageCount)
	require.NotNil(t, session.FirstMessage)
	assert.Equal(t, "Inspect the auth flow.", *session.FirstMessage)
	assert.Equal(t,
		dbPath+"#thread-001",
		database.GetSessionFilePath(
			t.Context(), "freebuff-desktop:thread-001",
		),
		"the stored source identity is the thread's own virtual path",
	)
	assert.True(t, session.HasTotalOutputTokens)
	assert.Equal(t, 120, session.TotalOutputTokens,
		"the parser owns the session rollup because every event it emits is "+
			"a session-sourced event the sync layer skips")
	assert.True(t, session.HasPeakContextTokens)
	assert.Equal(t, 1_000+3_000, session.PeakContextTokens,
		"the prompt is the 4,000-token input row recomposed as 1,000 "+
			"uncached input plus the 3,000 read from cache, never the "+
			"occupancy the store records beside it")

	messages, err := database.GetMessages(
		t.Context(), "freebuff-desktop:thread-001", 0, 100, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "user", messages[0].Role)
	require.Equal(t, "assistant", messages[1].Role)
	assert.Equal(t, "z-ai/glm-5.3-flash", messages[1].Model)

	events, err := database.GetUsageEvents(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.Len(t, events, 1,
		"the turn the app could not attribute emits no usage row")
	assert.Equal(t, "z-ai/glm-5.3-flash", events[0].Model)
	assert.Equal(t, 1_000, events[0].InputTokens)
	assert.Equal(t, 3_000, events[0].CacheReadInputTokens)
	assert.Equal(t, 120, events[0].OutputTokens)

	// A second pass over an unchanged store is a no-op, which is what the
	// dedicated pass buys: change detection compares the thread's mtime and
	// content fingerprint against the stored row.
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 0, Synced: 0})
}

// TestSyncFreebuffDesktopReparsesAnInPlaceMetricsRewrite pins the freshness
// rule that keeps this agent off the stored size and mtime skip. The store
// fills a turn's metrics in after its message row exists and the row's
// timestamp does not move, so only the content fingerprint sees the change.
func TestSyncFreebuffDesktopReparsesAnInPlaceMetricsRewrite(t *testing.T) {
	projectsRoot := t.TempDir()
	writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a",
		syncFreebuffDesktopFixtureThread("thread-001"),
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)

	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	// An in-place rewrite of the first turn's counters: the row keeps its seq
	// and its millisecond timestamp.
	store, err := sql.Open(
		"sqlite3",
		filepath.Join(projectsRoot, "demo-a", parser.FreebuffDesktopDBName),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	mustExecProcessProviderSQL(t, store, `
		UPDATE messages SET metrics_json = ? WHERE thread_id = ? AND seq = 2
	`, `{"context":{"usedTokens":64799,"windowTokens":1000000},`+
		`"usage":{"inputTokens":8000,"cachedInputTokens":3000,`+
		`"outputTokens":450},"costUsd":0,"usageIncomplete":0}`, "thread-001")

	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	session, err := database.GetSession(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, 450, session.TotalOutputTokens,
		"the rewritten counters must reach the session rollup")
	assert.Equal(t, 5_000+3_000, session.PeakContextTokens,
		"8,000 input of which 3,000 is cached recomposes the same prompt")

	events, err := database.GetUsageEvents(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.Len(t, events, 1)
	assert.Equal(t, 450, events[0].OutputTokens)
}

// TestSyncFreebuffDesktopSkipsABookkeepingRestamp pins that a thread-row
// restamp alone neither reparses nor rewrites the stored session. The desktop
// app advances updated_at on its own schedule (opening a project store,
// migrating one) without a new turn, which moves the thread's reported mtime.
// The content fingerprint hashes every field the parser reads, so a matching
// hash proves the stored row current despite that stat mismatch.
func TestSyncFreebuffDesktopSkipsABookkeepingRestamp(t *testing.T) {
	projectsRoot := t.TempDir()
	storePath := writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a",
		syncFreebuffDesktopFixtureThread("thread-001"),
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)

	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
	before, err := database.GetSession(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.NotNil(t, before)
	require.NotNil(t, before.TranscriptRevision)

	store, err := sql.Open("sqlite3", storePath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	mustExecProcessProviderSQL(t, store, `
		UPDATE threads SET updated_at = updated_at + 600000 WHERE id = 'thread-001'
	`)

	// The restamp moved the reported mtime, so only the content hash can prove
	// the thread unchanged.
	restamped := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 0, restamped.Synced,
		"a bookkeeping restamp must not reparse the thread")

	after, err := database.GetSession(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, *before.TranscriptRevision, *after.TranscriptRevision,
		"an identical reparse must not rewrite the transcript")
	assert.Equal(t, before.MessageCount, after.MessageCount)

	// A restamp alone is not a content change, but a restamp that also rewrites
	// a turn must still reach the archive.
	mustExecProcessProviderSQL(t, store, `
		UPDATE messages SET parts_json = '[{"kind":"text","text":"rewritten"}]'
		WHERE thread_id = 'thread-001' AND seq = 3
	`)
	mustExecProcessProviderSQL(t, store, `
		UPDATE threads SET updated_at = updated_at + 600000 WHERE id = 'thread-001'
	`)
	changed := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, changed.Synced,
		"a restamp beside a rewritten turn must reparse")
	messages, err := database.GetMessages(
		t.Context(), "freebuff-desktop:thread-001", 0, 100, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "rewritten", messages[2].Content)
}

// TestReconcileFreebuffDesktopRetiresDeletedThread proves a thread the user
// deleted from a store that is still present stops being an active session.
// The archived transcript stays readable; only presence changes. A store file
// that vanishes is a different case, covered below by PersistentArchive.
func TestReconcileFreebuffDesktopRetiresDeletedThread(t *testing.T) {
	projectsRoot := t.TempDir()
	dbPath := writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a",
		syncFreebuffDesktopFixtureThread("thread-001"),
		syncFreebuffDesktopFixtureThread("thread-002"),
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 2, Synced: 2})

	store, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	mustExecProcessProviderSQL(t, store, `
		DELETE FROM messages WHERE thread_id = 'thread-001';
		DELETE FROM threads WHERE id = 'thread-001';
	`)

	require.NoError(t, engine.ReconcileProviderRoots(
		t.Context(), parser.AgentFreebuffDesktop, []string{projectsRoot},
	))

	deleted, err := database.GetSessionFull(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.NotNil(t, deleted)
	assert.NotNil(t, deleted.SourceMissingAt,
		"a thread deleted from a store that is still present is missing, not active")
	kept, err := database.GetSessionFull(
		t.Context(), "freebuff-desktop:thread-002",
	)
	require.NoError(t, err)
	require.NotNil(t, kept)
	assert.Nil(t, kept.SourceMissingAt)

	messages, err := database.GetMessages(
		t.Context(), "freebuff-desktop:thread-001", 0, 100, true,
	)
	require.NoError(t, err)
	assert.NotEmpty(t, messages,
		"retiring a session keeps its archived transcript")
}

// freebuffDesktopToolThread is one thread whose assistant turn calls a tool
// whose result lives only in the run state's pruned recent history.
func freebuffDesktopToolThread(id string) syncFreebuffDesktopThread {
	turn := syncFreebuffDesktopTurn(
		"Reading the file.", 1_000, 0, 10, false, freebuffDesktopSyncTestTS+1,
	)
	turn.parts = `[{"kind":"text","text":"Reading the file."},` +
		`{"kind":"tool","id":"call-1","toolName":"read_files",` +
		`"input":{"paths":["a.go"]}}]`
	return syncFreebuffDesktopThread{
		id: id, title: "Tool result", status: "closed",
		model: "z-ai/glm-5.3-flash", outcome: "completed",
		harnessState: `{"sessionState":{"mainAgentState":` +
			`{"agentType":"freebuff-desktop-thread-local-v3",` +
			`"messageHistory":[{"role":"tool","toolName":"read_files",` +
			`"toolCallId":"call-1","content":[{"type":"json",` +
			`"value":"the archived output"}]}]},` +
			`"fileContext":{"agentTemplates":{` +
			`"freebuff-desktop-thread-local-v3":` +
			`{"model":"z-ai/glm-5.3-flash"}}}}}`,
		messages: []syncFreebuffDesktopMessage{
			{
				role:  "user",
				parts: `[{"kind":"text","text":"read it"}]`,
				ts:    freebuffDesktopSyncTestTS,
			},
			turn,
		},
	}
}

func freebuffDesktopToolResultText(
	t *testing.T, database *db.DB, sessionID string,
) string {
	t.Helper()
	messages, err := database.GetMessages(t.Context(), sessionID, 0, 100, true)
	require.NoError(t, err)
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			for _, event := range call.ResultEvents {
				if event.Content != "" {
					return event.Content
				}
			}
			if call.ResultContent != "" {
				return call.ResultContent
			}
		}
	}
	return ""
}

// TestSyncFreebuffDesktopKeepsArchivedToolResultWhenTheWindowPrunes pins the
// high finding: the store keeps results only for its most recent turns, so a
// result that leaves that window must survive a reparse from the archive. The
// parsed turn has the call but no result, which is exactly the shape the
// history policy restores.
func TestSyncFreebuffDesktopKeepsArchivedToolResultWhenTheWindowPrunes(
	t *testing.T,
) {
	projectsRoot := t.TempDir()
	dbPath := writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a", freebuffDesktopToolThread("thread-tool"),
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
	assert.Contains(t,
		freebuffDesktopToolResultText(t, database, "freebuff-desktop:thread-tool"),
		"the archived output",
		"the first parse captures the result from the recent history")

	store, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	// The app pruned its recent window: the call stays in the transcript and
	// the result is gone from the store, with no message row changed.
	mustExecProcessProviderSQL(t, store, `
		UPDATE threads SET harness_state = ? WHERE id = ?
	`, `{"sessionState":{"mainAgentState":`+
		`{"agentType":"freebuff-desktop-thread-local-v3",`+
		`"messageHistory":[]},"fileContext":{"agentTemplates":{`+
		`"freebuff-desktop-thread-local-v3":`+
		`{"model":"z-ai/glm-5.3-flash"}}}}}`, "thread-tool")

	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
	assert.Contains(t,
		freebuffDesktopToolResultText(t, database, "freebuff-desktop:thread-tool"),
		"the archived output",
		"a pruned result is restored from the archive instead of dropped")
	session, err := database.GetSessionFull(
		t.Context(), "freebuff-desktop:thread-tool",
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.TerminationStatus)
	assert.Equal(t, string(parser.TerminationClean), *session.TerminationStatus,
		"a restored trailing result clears the pending-call classification")
}

// TestReconcileFreebuffDesktopKeepsThreadsWhenTheStoreBecomesUnsupported
// proves a store that changes to a schema this parser cannot read does not
// prove its archived threads were deleted. Supported sibling stores still
// reconcile normally.
func TestReconcileFreebuffDesktopKeepsThreadsWhenTheStoreBecomesUnsupported(
	t *testing.T,
) {
	projectsRoot := t.TempDir()
	dbPath := writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a",
		syncFreebuffDesktopFixtureThread("thread-001"),
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	store, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	mustExecProcessProviderSQL(t, store,
		`ALTER TABLE messages RENAME TO messages_gone`)

	require.NoError(t, engine.ReconcileProviderRoots(
		t.Context(), parser.AgentFreebuffDesktop, []string{projectsRoot},
	))

	session, err := database.GetSessionFull(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt,
		"an unreadable store is not evidence that its threads were deleted")
}

// TestReconcileFreebuffDesktopKeepsThreadsWhenTheProjectDirectoryVanishes
// proves the PersistentArchive guarantee still holds after the app removes a
// project directory: the configured projects root is the only configured
// structure left, and the archived store path stays resolvable beneath it.
func TestReconcileFreebuffDesktopKeepsThreadsWhenTheProjectDirectoryVanishes(
	t *testing.T,
) {
	projectsRoot := t.TempDir()
	dbPath := writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a",
		syncFreebuffDesktopFixtureThread("thread-001"),
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	require.NoError(t, os.RemoveAll(filepath.Dir(dbPath)))
	require.NoError(t, engine.ReconcileProviderRoots(
		t.Context(), parser.AgentFreebuffDesktop, []string{projectsRoot},
	))

	session, err := database.GetSessionFull(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Nil(t, session.SourceMissingAt,
		"a vanished store keeps its archived threads")
}

// TestProviderSourceSupportsPersistedFreshnessExcludesFreebuffDesktop pins the
// deliberate omission. Joining that list would let the engine skip a source on
// a stored size and mtime match alone, and this store's timestamps are
// millisecond while a turn's rows are rewritten in place as it streams, so the
// stat skip would silently keep stale usage.
func TestProviderSourceSupportsPersistedFreshnessExcludesFreebuffDesktop(
	t *testing.T,
) {
	assert.False(t,
		providerSourceSupportsPersistedFreshness(
			parser.AgentFreebuffDesktop,
		),
		"only the content-hash freshness path is trustworthy for this store",
	)
	for _, agent := range []parser.AgentType{
		parser.AgentCrush,
		parser.AgentForge,
		parser.AgentGoose,
		parser.AgentWarp,
		parser.AgentZCode,
	} {
		assert.True(t,
			providerSourceSupportsPersistedFreshness(agent), agent,
		)
	}
}

// TestProviderChangedPathForceParseMatchesTheDedicatedPassBehavior pins the
// watcher half of joining the dedicated pass. Every Freebuff Desktop source is
// a virtual "<store>#<thread>" path and every event the store produces lands on
// the store file or its -wal and -shm siblings, so the shared-database branch
// of providerChangedPathForceParse returns exactly what the general
// provider-authoritative path already returned for this agent: no force. Store
// removal is likewise not a force, because this agent is absent from
// providerDeletedPhysicalSQLiteSource just as Crush and Warp are; its deleted
// threads are retired during a reconcile, where a store that is still present
// is authoritative for a thread's absence.
func TestProviderChangedPathForceParseMatchesTheDedicatedPassBehavior(
	t *testing.T,
) {
	dbPath := filepath.Join(t.TempDir(), "demo", parser.FreebuffDesktopDBName)
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	sourcePath := dbPath + "#thread-001"

	for _, tc := range []struct {
		name      string
		source    string
		eventPath string
		eventKind string
	}{
		{
			name: "a wal append", source: sourcePath,
			eventPath: dbPath + "-wal", eventKind: "write",
		},
		{
			name: "a commit to the store", source: sourcePath,
			eventPath: dbPath, eventKind: "write",
		},
		{
			name: "a shared-memory write", source: sourcePath,
			eventPath: dbPath + "-shm", eventKind: "write",
		},
		{
			name: "removing the store", source: sourcePath,
			eventPath: dbPath, eventKind: "remove",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.False(t, providerChangedPathForceParse(
				parser.AgentFreebuffDesktop, tc.source, tc.eventPath,
				tc.eventKind,
				parser.ProviderMigrationProviderAuthoritative,
			))
		})
	}
}

// TestClassifyFreebuffDesktopChangedPathRunsTheThread proves the watcher still
// reaches the threads after the dedicated pass takes over discovery. The store
// writes one WAL file for every thread it touches, so a WAL event has to
// resolve back to the thread it changed, and the thread's own fingerprint is
// what decides whether it reparses.
func TestClassifyFreebuffDesktopChangedPathRunsTheThread(t *testing.T) {
	projectsRoot := t.TempDir()
	dbPath := writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a",
		syncFreebuffDesktopFixtureThread("thread-001"),
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)

	files := requireClassifyProviderChangedPath(t, engine, dbPath)
	require.Len(t, files, 1)
	assert.Equal(t, dbPath+"#thread-001", files[0].Path)
	assert.Equal(t, parser.AgentFreebuffDesktop, files[0].Agent)
	assert.False(t, files[0].ForceParse)

	result := engine.processFile(t.Context(), files[0])
	require.NoError(t, result.err)
	require.Len(t, result.results, 1)
	assert.Equal(t, "freebuff-desktop:thread-001", result.results[0].Session.ID)
	require.Len(t, result.results[0].UsageEvents, 1)
	assert.Equal(t, 120, result.results[0].UsageEvents[0].OutputTokens)
}

func TestSyncFreebuffDesktopRefreshesProjectMetadata(t *testing.T) {
	root := t.TempDir()
	path := writeSyncFreebuffDesktopStore(t, root, "demo", syncFreebuffDesktopFixtureThread("thread-001"))
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{
		parser.AgentFreebuffDesktop: {root},
	}, Machine: "devbox"})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	require.NoError(t, os.WriteFile(
		filepath.Join(filepath.Dir(path), "project.json"),
		[]byte(`{"projectPath":"/workspace/renamed"}`), 0o600,
	))
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})
	session, err := archive.GetSession(t.Context(), "freebuff-desktop:thread-001")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "/workspace/renamed", session.Cwd)
	runSyncAndAssert(t, engine, SyncStats{})
}

func TestSyncFreebuffDesktopKeepsThreadsSharingAnID(t *testing.T) {
	root := t.TempDir()
	a := syncFreebuffDesktopFixtureThread("same-thread")
	a.rootPath = "/workspace/a"
	b := syncFreebuffDesktopFixtureThread("same-thread")
	b.rootPath = "/workspace/b"
	writeSyncFreebuffDesktopStore(t, root, "demo-a", a)
	pathB := writeSyncFreebuffDesktopStore(t, root, "demo-b", b)
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{AgentDirs: map[parser.AgentType][]string{
		parser.AgentFreebuffDesktop: {root},
	}, Machine: "devbox"})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 2, Synced: 2})
	runSyncAndAssert(t, engine, SyncStats{})

	page, err := archive.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 2)
	byCwd := make(map[string]string)
	for _, session := range page.Sessions {
		byCwd[session.Cwd] = session.ID
		assert.Empty(t, session.RelationshipType)
		events, err := archive.GetUsageEvents(t.Context(), session.ID)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, 120, events[0].OutputTokens)
	}
	assert.Equal(t, "freebuff-desktop:same-thread", byCwd["/workspace/a"])
	altID := byCwd["/workspace/b"]
	require.Contains(t, altID, "_alt-")

	// A reconciliation pass re-reads group membership. The alternate session's
	// id carries a path-derived suffix; rejecting it would tombstone a thread
	// that is still present in its store.
	require.NoError(t, engine.ReconcileProviderRoots(
		t.Context(), parser.AgentFreebuffDesktop, []string{root},
	))
	page, err = archive.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 2)
	for _, session := range page.Sessions {
		assert.Nil(t, session.SourceMissingAt,
			"both stores still hold their thread: %s", session.ID)
	}

	provider, ok := parser.NewProvider(parser.AgentFreebuffDesktop, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	req := parser.FindSourceRequest{FullSessionID: altID, StoredFilePath: pathB + "#same-thread", RequireFreshSource: true}
	source, found, err := provider.FindSource(t.Context(), req)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, req.StoredFilePath, source.DisplayPath)

	req.StoredFilePath = ""
	_, found, err = provider.FindSource(t.Context(), req)
	require.NoError(t, err)
	assert.False(t, found)
}

// TestSyncFreebuffDesktopDoesNotReuseAnArchivedIDAfterItsStoreDisappears pins
// the High finding: thread ids are assigned by the app and can repeat across
// stores, so a newcomer in another store is not the archived thread's
// successor just because that store is gone. Reusing the id would overwrite
// the archived transcript and its usage.
func TestSyncFreebuffDesktopDoesNotReuseAnArchivedIDAfterItsStoreDisappears(
	t *testing.T,
) {
	root := t.TempDir()
	a := syncFreebuffDesktopFixtureThread("same-thread")
	a.rootPath = "/workspace/a"
	pathA := writeSyncFreebuffDesktopStore(t, root, "demo-a", a)
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {root},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	require.NoError(t, os.RemoveAll(filepath.Dir(pathA)))

	b := syncFreebuffDesktopFixtureThread("same-thread")
	b.rootPath = "/workspace/b"
	writeSyncFreebuffDesktopStore(t, root, "demo-b", b)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	page, err := archive.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 2,
		"the newcomer must not overwrite the archived thread")
	byCwd := make(map[string]string, len(page.Sessions))
	for _, session := range page.Sessions {
		byCwd[session.Cwd] = session.ID
	}
	assert.Equal(t, "freebuff-desktop:same-thread", byCwd["/workspace/a"],
		"the vanished store's thread keeps its archived identity")
	altID := byCwd["/workspace/b"]
	require.Contains(t, altID, "_alt-",
		"an independent thread with the same id gets its own identity")
}

// TestSyncFreebuffDesktopKeepsTheMachineLabelOfAConfiguredDatabaseFile pins the
// label of a root configured as the store file itself. Discovery expands that
// root into the directory owning the store, so a session must carry the
// configured location the operator labeled rather than the expanded directory.
func TestSyncFreebuffDesktopKeepsTheMachineLabelOfAConfiguredDatabaseFile(
	t *testing.T,
) {
	projectsRoot := t.TempDir()
	dbPath := writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a", syncFreebuffDesktopFixtureThread("thread-001"),
	)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {dbPath},
		},
		SourceMachines: map[parser.AgentType]map[string]string{
			parser.AgentFreebuffDesktop: {dbPath: "remote-box"},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	session, err := database.GetSession(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "remote-box", session.Machine,
		"the labeled root is the store file, not the directory discovery reads")

	// The daemon reconciles the roots as configured, so the collapsed root
	// must keep the label on every later pass too. The thread must actually be
	// re-read: an unchanged store would let the pass reuse the stored label and
	// hide a scope that lost the configured spelling. Rewrite a turn in place
	// without moving any timestamp, so only the content fingerprint notices.
	store, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	mustExecProcessProviderSQL(t, store, `
		UPDATE messages SET parts_json = '[{"kind":"text","text":"second, rewritten"}]'
		WHERE thread_id = 'thread-001' AND seq = 3
	`)
	require.NoError(t, engine.ReconcileProviderRoots(
		t.Context(), parser.AgentFreebuffDesktop, []string{dbPath},
	))
	session, err = database.GetSession(
		t.Context(), "freebuff-desktop:thread-001",
	)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "remote-box", session.Machine,
		"a refresh keeps the label the store file was configured with")
	messages, err := database.GetMessages(
		t.Context(), "freebuff-desktop:thread-001", 0, 100, true,
	)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "second, rewritten", messages[2].Content,
		"the scheduled scan must re-read the store it labeled")

	// A thread the scan meets for the first time has no stored label to reuse:
	// the pass itself must admit it under the configured machine.
	mustExecProcessProviderSQL(t, store, `
		INSERT INTO threads (
			id, project_id, project_path, title, status, created_at, updated_at
		) VALUES ('thread-002', 'project-1', '/workspace/demo', 'Second thread',
			'closed', ?, ?)
	`, freebuffDesktopSyncTestTS, freebuffDesktopSyncTestTS)
	mustExecProcessProviderSQL(t, store, `
		INSERT INTO messages (thread_id, role, parts_json, ts)
		VALUES ('thread-002', 'user', '[{"kind":"text","text":"hello"}]', ?)
	`, freebuffDesktopSyncTestTS)
	require.NoError(t, engine.ReconcileProviderRoots(
		t.Context(), parser.AgentFreebuffDesktop, []string{dbPath},
	))
	newSession, err := database.GetSession(
		t.Context(), "freebuff-desktop:thread-002",
	)
	require.NoError(t, err)
	require.NotNil(t, newSession, "the scan must import the new thread")
	assert.Equal(t, "remote-box", newSession.Machine,
		"a thread first imported by the scan keeps the store file's label")
}

// TestSourceMtimeSeesAFreebuffDesktopEditWithoutATimestampChange pins the
// polling fallback: the desktop store rewrites a turn in place at millisecond
// resolution, so a fresh message, usage, or agent-state value can arrive with
// every timestamp unchanged. The freshness token must carry the content digest
// or the watcher's polling never refreshes the open session.
func TestSourceMtimeSeesAFreebuffDesktopEditWithoutATimestampChange(
	t *testing.T,
) {
	projectsRoot := t.TempDir()
	dbPath := writeSyncFreebuffDesktopStore(
		t, projectsRoot, "demo-a",
		syncFreebuffDesktopFixtureThread("thread-001"),
	)
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {projectsRoot},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 1, Synced: 1})

	before := engine.SourceMtime(t.Context(), "freebuff-desktop:thread-001")
	require.NotZero(t, before)

	store, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	mustExecProcessProviderSQL(t, store, `
		UPDATE messages SET parts_json = '[{"kind":"text","text":"edited in place"}]'
		WHERE thread_id = 'thread-001' AND seq = 2
	`)

	after := engine.SourceMtime(t.Context(), "freebuff-desktop:thread-001")
	assert.NotEqual(t, before, after,
		"an edit that keeps every timestamp must still move the polling token")
}

// TestSourceMtimeResolvesADuplicateThreadIDThroughItsStoredPath pins the
// freshness lookup of a thread stored under an alternate id. Both stores hold
// the same app-assigned thread id, so a lookup by id alone finds the base
// session or nothing; only the archived source path names the right store.
func TestSourceMtimeResolvesADuplicateThreadIDThroughItsStoredPath(t *testing.T) {
	root := t.TempDir()
	a := syncFreebuffDesktopFixtureThread("same-thread")
	a.rootPath = "/workspace/a"
	a.updatedAt = freebuffDesktopSyncTestTS + 1_000
	b := syncFreebuffDesktopFixtureThread("same-thread")
	b.rootPath = "/workspace/b"
	b.updatedAt = freebuffDesktopSyncTestTS + 9_000
	writeSyncFreebuffDesktopStore(t, root, "demo-a", a)
	pathB := writeSyncFreebuffDesktopStore(t, root, "demo-b", b)
	archive := openTestDB(t)
	engine := NewEngine(t.Context(), archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{
			parser.AgentFreebuffDesktop: {root},
		},
		Machine: "devbox",
	})
	t.Cleanup(engine.Close)
	runSyncAndAssert(t, engine, SyncStats{TotalSessions: 2, Synced: 2})

	page, err := archive.ListSessions(t.Context(), db.SessionFilter{})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 2)
	altID := ""
	for _, session := range page.Sessions {
		if session.Cwd == "/workspace/b" {
			altID = session.ID
		}
	}
	require.Contains(t, altID, "_alt-")

	baseMtime := engine.SourceMtime(t.Context(), "freebuff-desktop:same-thread")
	require.NotZero(t, baseMtime)
	altMtime := engine.SourceMtime(t.Context(), altID)
	require.NotZero(t, altMtime,
		"a duplicate-id session is reachable through its stored source path")
	assert.Equal(t,
		archive.GetSessionFilePath(t.Context(), altID),
		pathB+"#same-thread",
	)
	// The two stores carry different thread stamps, so a lookup that opened
	// the wrong store (or fell back to the base session) would report the same
	// timestamp for both.
	assert.NotEqual(t, baseMtime, altMtime,
		"each duplicate-id session must report the store its path names")

	// Advance only the alternate store: its token must move, and the base
	// session in the other store must not.
	store, err := sql.Open("sqlite3", pathB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	mustExecProcessProviderSQL(t, store, `
		UPDATE threads SET updated_at = updated_at + 600000 WHERE id = 'same-thread'
	`)
	assert.NotEqual(t, altMtime, engine.SourceMtime(t.Context(), altID),
		"advancing the alternate store must move its own token")
	assert.Equal(t, baseMtime,
		engine.SourceMtime(t.Context(), "freebuff-desktop:same-thread"),
		"the other store's session must not move")
}
