package sync_test

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestSourceExclusionSyncLifecycle(t *testing.T) {
	t.Parallel()
	env := &testEnv{db: dbtest.OpenTestDB(t), claudeDir: t.TempDir()}
	newEngine := func(patterns []string) *sync.Engine {
		e := sync.NewEngine(t.Context(), env.db, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {env.claudeDir}}, Machine: "local", ExcludeSourcePatterns: patterns})
		t.Cleanup(e.Close)
		return e
	}
	content := testjsonl.NewSessionBuilder().AddClaudeUser(tsEarly, "First", "/workspace").AddClaudeAssistant(tsEarlyS5, "ok").String()
	grown := testjsonl.NewSessionBuilder().AddClaudeUser(tsEarly, "First", "/workspace").AddClaudeAssistant(tsEarlyS5, "ok").AddClaudeUser(tsEarlyS5, "Next", "/workspace").String()
	path := env.writeClaudeSessionForProject(t, "/workspace", "old.jsonl", content)
	env.engine = newEngine(nil)
	env.engine.SyncAll(t.Context(), nil)
	assertSessionMessageCount(t, env.db, "old", 2)
	env.writeClaudeSessionForProject(t, "/workspace", "new.jsonl", content)
	require.NoError(t, os.WriteFile(path, []byte(grown), 0o644))
	env.engine = newEngine([]string{"*.jsonl"})
	env.engine.SyncAll(t.Context(), nil)
	_, err := env.engine.SyncChangedPathPlanContext(t.Context(), sync.ChangedPathPlan{Files: []parser.DiscoveredFile{{Path: path, Agent: parser.AgentClaude}}}, nil)
	require.NoError(t, err)
	require.NoError(t, env.engine.ReconcileWatchRootsAfterLostEvents(t.Context(), []string{env.claudeDir}, false))
	require.ErrorIs(t, env.engine.SyncSingleSessionContext(t.Context(), "old"), sync.ErrSourceExcluded)
	require.NoError(t, env.engine.TrySyncSessionWithSubagentsContext(t.Context(), "old"))
	assertSessionMessageCount(t, env.db, "old", 2)
	sess, err := env.db.GetSession(t.Context(), "new")
	require.NoError(t, err)
	assert.Nil(t, sess)
	stats := env.engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)
	assertSessionMessageCount(t, env.db, "old", 2)
	env.engine = newEngine(nil)
	env.engine.SyncAll(t.Context(), nil)
	assertSessionMessageCount(t, env.db, "old", 3)
	assertSessionMessageCount(t, env.db, "new", 2)
}

func TestSourceExclusionKiroDatabaseWAL(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "data.sqlite3")
	require.NoError(t, os.WriteFile(path, []byte("not sqlite"), 0o644))
	require.NoError(t, os.WriteFile(path+"-wal", []byte("pending data"), 0o644))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentKiro: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"data.sqlite3-wal"}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Empty(t, stats.Warnings)
}

func TestSourceExclusionKiroPreservesDatabaseAgainstLegacy(t *testing.T) {
	for _, pattern := range []string{"data.sqlite3", "data.sqlite3-wal"} {
		t.Run(pattern, func(t *testing.T) {
			root := t.TempDir()
			store := createKiroSQLiteDB(t, root)
			store.addSession(t, "/workspace", "overlap-session", readKiroSQLiteFixture(t, "overlap_payload.json"), 1779015600000, 1779015610000)
			writeLegacyKiroSession(t, root, "overlap-session", "older copy")
			database := dbtest.OpenTestDB(t)
			config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentKiro: {root}}, Machine: "local"}
			allowed := sync.NewEngine(t.Context(), database, config)
			t.Cleanup(allowed.Close)
			stats := allowed.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			before, err := database.GetAllMessages(t.Context(), "kiro:overlap-session")
			require.NoError(t, err)
			require.NotEmpty(t, before)
			if pattern == "data.sqlite3-wal" {
				_, err = store.db.ExecContext(t.Context(), `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; UPDATE conversations_v2 SET updated_at=updated_at+1`)
				require.NoError(t, err)
			}
			config.ExcludeSourcePatterns = []string{pattern}
			excluded := sync.NewEngine(t.Context(), database, config)
			t.Cleanup(excluded.Close)
			stats = excluded.SyncAll(t.Context(), nil)
			assert.Zero(t, stats.Failed)
			after, err := database.GetAllMessages(t.Context(), "kiro:overlap-session")
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestSourceExclusionKiloLegacyMessages(t *testing.T) {
	root := t.TempDir()
	for _, id := range []string{"skip", "keep"} {
		dir := filepath.Join(root, "tasks", id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "task_metadata.json"), []byte(`{"files_in_context":[]}`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "ui_messages.json"), []byte(`[{"ts":1700000000000,"type":"say","say":"text","text":"hello"}]`), 0o600))
	}
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentKiloLegacy: {root}}, Machine: "local", ExcludeSourcePatterns: []string{filepath.Join("tasks", "skip", "ui_messages.json")}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assertSessionMessageCount(t, database, "kilo-legacy:keep", 1)
	session, err := database.GetSession(t.Context(), "kilo-legacy:skip")
	require.NoError(t, err)
	assert.Nil(t, session)
}

func TestSourceExclusionOpenHandsEvents(t *testing.T) {
	for _, pattern := range []string{"events", "event-private.json"} {
		t.Run(pattern, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "session-1")
			events := filepath.Join(dir, "events")
			require.NoError(t, os.MkdirAll(events, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "base_state.json"), []byte(`{"id":"session-1"}`), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "TASKS.json"), []byte(`[]`), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(events, "event-private.json"), []byte(`{"id":"e0","source":"user","llm_message":{"role":"user","content":[{"type":"text","text":"hello"}]},"kind":"MessageEvent"}`), 0o600))
			baseline := dbtest.OpenTestDB(t)
			allowed := sync.NewEngine(t.Context(), baseline, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenHands: {root}}, Machine: "local"})
			t.Cleanup(allowed.Close)
			allowed.SyncAll(t.Context(), nil)
			assertSessionMessageCount(t, baseline, "openhands:session-1", 1)
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenHands: {root}}, Machine: "local", ExcludeSourcePatterns: []string{pattern}})
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(t.Context(), nil)
			assert.Zero(t, stats.Failed)
			session, err := database.GetSession(t.Context(), "openhands:session-1")
			require.NoError(t, err)
			assert.Nil(t, session)
		})
	}
}

func TestSourceExclusionCursorStore(t *testing.T) {
	root := t.TempDir()
	projects := filepath.Join(root, "projects")
	chats := filepath.Join(root, "chats")
	id := "11111111-2222-4333-8444-555555555555"
	transcript := filepath.Join(projects, "project", "agent-transcripts", id+".jsonl")
	store := filepath.Join(chats, "workspace", id, "store.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(transcript), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(store), 0o755))
	require.NoError(t, os.WriteFile(transcript, []byte(`{"role":"user","message":{"content":"<user_query>hello</user_query>"}}`+"\n"), 0o600))
	conn, err := sql.Open("sqlite3", store)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT); CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB);`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCursor: {projects}}, ProviderMetadata: map[parser.AgentType]map[string][]string{parser.AgentCursor: {projects: {chats}}}, Machine: "local"}
	baseline := dbtest.OpenTestDB(t)
	allowed := sync.NewEngine(t.Context(), baseline, config)
	t.Cleanup(allowed.Close)
	stats := allowed.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)
	database := dbtest.OpenTestDB(t)
	config.ExcludeSourcePatterns = []string{"store.db"}
	excluded := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(excluded.Close)
	stats = excluded.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, stats.Skipped)
	session, err := database.GetSession(t.Context(), "cursor:"+id)
	require.NoError(t, err)
	assert.Nil(t, session)
}

func TestSourceExclusionClaudeJournalName(t *testing.T) {
	t.Parallel()
	env := &testEnv{db: dbtest.OpenTestDB(t), claudeDir: t.TempDir()}
	env.engine = sync.NewEngine(t.Context(), env.db, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {env.claudeDir}}, Machine: "local", ExcludeSourcePatterns: []string{"one.jsonl-wal"}})
	t.Cleanup(env.engine.Close)
	content := testjsonl.NewSessionBuilder().AddClaudeUser(tsEarly, "Hello", "/workspace").AddClaudeAssistant(tsEarlyS5, "ok").String()
	path := env.writeClaudeSessionForProject(t, "/workspace", "one.jsonl", content)
	env.writeClaudeSessionForProject(t, "/workspace", "two.jsonl", content)
	require.NoError(t, os.WriteFile(path+"-wal", []byte("unrelated"), 0o600))
	stats := env.engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	assertSessionMessageCount(t, env.db, "one", 2)
	assertSessionMessageCount(t, env.db, "two", 2)
}

func TestSourceExclusionSharedContainer(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	oc := createOpenCodeDB(t, root)
	oc.addProject(t, "project-a", "/workspace/project-a")
	oc.addSession(t, "session-a", "project-a", 1700000000000, 1700000001000)
	oc.addMessage(t, "message-a", "session-a", "user", 1700000000000)
	oc.addTextPart(t, "part-a", "session-a", "message-a", "hello", 1700000000000)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"opencode.db"}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	session, err := database.GetSession(t.Context(), "opencode:session-a")
	require.NoError(t, err)
	assert.Nil(t, session)
}

func TestSourceExcludedOpenCodePolling(t *testing.T) {
	root := t.TempDir()
	oc := createOpenCodeDB(t, root)
	oc.addProject(t, "project-a", "/workspace/project-a")
	oc.addSession(t, "session-a", "project-a", 1000, 1000)
	oc.addMessage(t, "message-a", "session-a", "user", 1000)
	oc.addTextPart(t, "part-a", "session-a", "message-a", "hello", 1000)
	database := dbtest.OpenTestDB(t)
	config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local"}
	allowed := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(allowed.Close)
	allowed.SyncAll(t.Context(), nil)
	assertSessionMessageCount(t, database, "opencode:session-a", 1)
	config.ExcludeSourcePatterns = []string{"opencode.db"}
	excluded := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(excluded.Close)
	assert.Zero(t, excluded.SourceMtime(t.Context(), "opencode:session-a"))
	assertSessionMessageCount(t, database, "opencode:session-a", 1)
}

func TestOpenCodeUnchangedSessionsDoNotReadMessagesWithPattern(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions cannot restrict root")
	}
	for _, count := range []int{30, 60} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			root := t.TempDir()
			storage := createOpenCodeStorageFixture(t, root)
			var messages [][]string
			var parts []string
			for i := range count {
				id := fmt.Sprintf("session-%03d", i)
				storage.addSession(t, "project-a", id, "/project", "", 1000, 1000)
				var paths []string
				for j := range 30 {
					msg := fmt.Sprintf("message-%03d-%03d", i, j)
					paths = append(paths, storage.addMessage(t, id, msg, "user", int64(1000+j), nil))
					part := storage.addTextPart(t, id, msg, "part", "hello", int64(1000+j))
					if j == 0 {
						parts = append(parts, part)
					}
				}
				messages = append(messages, paths)
			}
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"unrelated"}})
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			require.Equal(t, count, stats.Synced)
			for _, session := range messages {
				for _, path := range session {
					require.NoError(t, os.Chmod(path, 0))
				}
			}
			t.Cleanup(func() {
				for _, session := range messages {
					for _, path := range session {
						_ = os.Chmod(path, 0o600)
					}
				}
			})
			stats = engine.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			assert.Equal(t, count, stats.Skipped)
			for _, path := range messages[0] {
				require.NoError(t, os.Chmod(path, 0o600))
			}
			require.NoError(t, os.WriteFile(parts[0], []byte(`{"id":"part","type":"text","text":"updated"}`), 0o600))
			stats = engine.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			assert.Equal(t, 1, stats.Synced)
			assert.Equal(t, count-1, stats.Skipped)
		})
	}
}

func TestSourceExclusionMixedInitialSync(t *testing.T) {
	t.Parallel()
	env := &testEnv{db: dbtest.OpenTestDB(t), claudeDir: t.TempDir()}
	env.engine = sync.NewEngine(t.Context(), env.db, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {env.claudeDir}}, Machine: "local", ExcludeSourcePatterns: []string{"skip.jsonl"}})
	t.Cleanup(env.engine.Close)
	content := testjsonl.NewSessionBuilder().AddClaudeUser(tsEarly, "Hello", "/workspace").AddClaudeAssistant(tsEarlyS5, "ok").String()
	env.writeClaudeSessionForProject(t, "/workspace", "keep.jsonl", content)
	env.writeClaudeSessionForProject(t, "/workspace", "skip.jsonl", content)
	stats := env.engine.SyncAll(t.Context(), nil)
	require.False(t, stats.Aborted)
	assertSessionMessageCount(t, env.db, "keep", 2)
	session, err := env.db.GetSession(t.Context(), "skip")
	require.NoError(t, err)
	assert.Nil(t, session)
}

func TestSourceExclusionFxNestedRoot(t *testing.T) {
	t.Parallel()
	outer := t.TempDir()
	root := filepath.Join(outer, "nested")
	for _, id := range []string{"skip", "keep"} {
		dir := filepath.Join(root, id)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "session.json"), []byte(`{"schema_version":4}`), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(`{"schema_version":3,"timestamp_ms":1000,"event":{"user":{"text":"hello"}}}`+"\n"), 0o600))
	}
	database := dbtest.OpenTestDB(t)
	config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {outer, root}}, Machine: "local", ExcludeSourcePatterns: []string{filepath.Join("skip", "events.jsonl")}}
	excluded := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(excluded.Close)
	stats := excluded.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	assertSessionMessageCount(t, database, "fx:keep", 1)
	assertSkipped := func() {
		t.Helper()
		session, err := database.GetSession(t.Context(), "fx:skip")
		require.NoError(t, err)
		assert.Nil(t, session)
	}
	assertSkipped()
	require.NoError(t, excluded.SyncPathsContext(t.Context(), []string{filepath.Join(root, "skip", "events.jsonl")}))
	assertSkipped()
	require.ErrorIs(t, excluded.SyncSingleSessionContext(t.Context(), "fx:skip"), sync.ErrSourceExcluded)
	assertSkipped()
	config.ExcludeSourcePatterns = nil
	allowed := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(allowed.Close)
	stats = allowed.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	assertSessionMessageCount(t, database, "fx:skip", 1)
}

func TestSourceExclusionOpenCodeStoragePart(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	storage := createOpenCodeStorageFixture(t, root)
	storage.addSession(t, "project-a", "session-a", "/workspace/project-a", "Session", 1700000000000, 1700000001000)
	storage.addMessage(t, "session-a", "message-a", "user", 1700000000000, nil)
	partPath := storage.addTextPart(t, "session-a", "message-a", "part-a", "hello", 1700000000000)
	database := dbtest.OpenTestDB(t)
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"part-a.json"}}
	engine := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	session, err := database.GetSession(t.Context(), "opencode:session-a")
	require.NoError(t, err)
	assert.Nil(t, session)
	cfg.ExcludeSourcePatterns = nil
	again := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(again.Close)
	again.SyncAll(t.Context(), nil)
	assertSessionMessageCount(t, database, "opencode:session-a", 1)
	storage.addTextPart(t, "session-a", "message-a", "part-a", "updated", 1700000000000)
	cfg.ExcludeSourcePatterns = []string{"part-a.json"}
	excluded := sync.NewEngine(t.Context(), database, cfg)
	t.Cleanup(excluded.Close)
	assert.Zero(t, excluded.SourceMtime(t.Context(), "opencode:session-a"))
	require.ErrorIs(t, excluded.SyncSingleSessionContext(t.Context(), "opencode:session-a"), sync.ErrSourceExcluded)
	require.NoError(t, excluded.SyncPathsContext(t.Context(), []string{partPath}))
	messages, err := database.GetAllMessages(t.Context(), "opencode:session-a")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "hello", messages[0].Content)
}

func TestSourceExcludedOpenCodeProjectBeforeFreshness(t *testing.T) {
	root := t.TempDir()
	storage := createOpenCodeStorageFixture(t, root)
	storage.addSession(t, "project-a", "session-a", "", "", 1000, 1000)
	storage.addMessage(t, "session-a", "message-a", "user", 1000, nil)
	storage.addTextPart(t, "session-a", "message-a", "part-a", "hello", 1000)
	storage.writeJSON(t, filepath.Join(root, "storage", "project", "project-a.json"), map[string]any{"id": "project-a", "worktree": "/project-a"})
	database := dbtest.OpenTestDB(t)
	config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"project-a.json"}}
	engine := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	session, err := database.GetSession(t.Context(), "opencode:session-a")
	require.NoError(t, err)
	assert.Nil(t, session)
	config.ExcludeSourcePatterns = nil
	again := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(again.Close)
	again.SyncAll(t.Context(), nil)
	assertSessionMessageCount(t, database, "opencode:session-a", 1)
}

func TestSourceExcludedCorruptOpenCodeDatabase(t *testing.T) {
	t.Parallel()
	openCodeRoot := t.TempDir()
	openCode := createOpenCodeDB(t, openCodeRoot)
	openCode.addProject(t, "project-a", "/project-a")
	openCode.addSession(t, "session-a", "project-a", 1000, 1000)
	openCode.addMessage(t, "message-a", "session-a", "user", 1000)
	openCode.addTextPart(t, "part-a", "session-a", "message-a", "archived message", 1000)
	database := dbtest.OpenTestDB(t)
	config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {openCodeRoot}}, Machine: "local"}
	initial := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(initial.Close)
	stats := initial.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	archived, err := database.GetAllMessages(t.Context(), "opencode:session-a")
	require.NoError(t, err)
	require.Len(t, archived, 1)
	require.Equal(t, "archived message", archived[0].Content)
	require.NoError(t, openCode.db.Close())
	require.NoError(t, os.WriteFile(openCode.path, []byte("invalid database"), 0o600))
	claudeRoot := t.TempDir()
	project := filepath.Join(claudeRoot, "project")
	require.NoError(t, os.MkdirAll(project, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(project, "session-b.jsonl"), []byte(`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"allowed message"}}`+"\n"), 0o600))
	config.AgentDirs[parser.AgentClaude] = []string{claudeRoot}
	config.ExcludeSourcePatterns = []string{"opencode.db"}
	excluded := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(excluded.Close)
	stats = excluded.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	allowed, err := database.GetAllMessages(t.Context(), "session-b")
	require.NoError(t, err)
	require.Len(t, allowed, 1)
	assert.Equal(t, "allowed message", allowed[0].Content)
	messages, err := database.GetAllMessages(t.Context(), "opencode:session-a")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, archived[0].Content, messages[0].Content)
}

func TestSourceExcludedAntigravityContentLifecycle(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
			dbPath := filepath.Join(root, "conversations", id+".db")
			require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
			if agent == parser.AgentAntigravity {
				copyAntigravityCLITestSchemaTemplate(t, dbPath)
			} else {
				createAntigravityCLIDisplayStepDB(t, dbPath, "prompt")
			}
			brain := testjsonl.WriteAntigravityBrainTranscript(t, root, id, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"prompt"}`+"\n")
			pattern := "transcript.jsonl"
			if agent == parser.AgentAntigravityCLI {
				pattern = "history.jsonl"
				require.NoError(t, os.WriteFile(filepath.Join(root, pattern), []byte(`{"conversationId":"`+id+`","text":"prompt"}`+"\n"), 0o600))
			}
			database := dbtest.OpenTestDB(t)
			config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", ExcludeSourcePatterns: []string{pattern}}
			newEngine := func() *sync.Engine { e := sync.NewEngine(t.Context(), database, config); t.Cleanup(e.Close); return e }
			excluded := newEngine()
			stats := excluded.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			sessionID := string(agent) + ":" + id
			session, err := database.GetSession(t.Context(), sessionID)
			require.NoError(t, err)
			assert.Nil(t, session)
			config.ExcludeSourcePatterns = nil
			allowed := newEngine()
			allowed.SyncAll(t.Context(), nil)
			before, err := database.GetAllMessages(t.Context(), sessionID)
			require.NoError(t, err)
			require.NotEmpty(t, before)
			writer := openAntigravityCLITestDB(t, dbPath)
			insertAntigravityCLIStep(t, writer, 1, 15, "new response")
			require.NoError(t, writer.Close())
			assertArchived := func() {
				t.Helper()
				after, err := database.GetAllMessages(t.Context(), sessionID)
				require.NoError(t, err)
				assert.Equal(t, before, after)
			}
			config.ExcludeSourcePatterns = []string{pattern}
			excluded = newEngine()
			require.NoError(t, excluded.SyncPathsContext(t.Context(), []string{brain}))
			assertArchived()
			require.ErrorIs(t, excluded.SyncSingleSessionContext(t.Context(), sessionID), sync.ErrSourceExcluded)
			assertArchived()
			excluded.SyncAll(t.Context(), nil)
			assertArchived()
			stats = excluded.ResyncAll(t.Context(), nil)
			require.False(t, stats.Aborted, "%v", stats.Warnings)
			assertArchived()
		})
	}
}

func TestSourceExcludedAntigravitySummary(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentAntigravity, parser.AgentAntigravityCLI} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			id := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
			path := filepath.Join(root, "conversations", id+".db")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			if agent == parser.AgentAntigravity {
				copyAntigravityCLITestSchemaTemplate(t, path)
			} else {
				createAntigravityCLIDisplayStepDB(t, path, "prompt")
			}
			testjsonl.WriteAntigravityBrainTranscript(t, root, id, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"prompt"}`+"\n")
			testjsonl.WriteAntigravitySummaries(t, root, map[string]testjsonl.AntigravitySummary{id: {WorkspaceURIs: `["file:///workspace/private"]`}})
			database := dbtest.OpenTestDB(t)
			config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"conversation_summaries.db"}}
			excluded := sync.NewEngine(t.Context(), database, config)
			t.Cleanup(excluded.Close)
			stats := excluded.SyncAll(t.Context(), nil)
			require.Zero(t, stats.Failed)
			session, err := database.GetSession(t.Context(), string(agent)+":"+id)
			require.NoError(t, err)
			assert.Nil(t, session)
			config.ExcludeSourcePatterns = nil
			allowed := sync.NewEngine(t.Context(), database, config)
			t.Cleanup(allowed.Close)
			allowed.SyncAll(t.Context(), nil)
			session, err = database.GetSession(t.Context(), string(agent)+":"+id)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, "/workspace/private", session.Cwd)
		})
	}
}

func TestOpenCodeBadStorageDoesNotBlockOtherSourcesWithPattern(t *testing.T) {
	root := t.TempDir()
	store := createOpenCodeDB(t, root)
	store.addProject(t, "project-a", "/project")
	store.addSession(t, "session-db", "project-a", 1000, 1000)
	store.addMessage(t, "message-db", "session-db", "user", 1000)
	store.addTextPart(t, "part-db", "session-db", "message-db", "database message", 1000)
	sessionDir := filepath.Join(root, "storage", "session", "project-a")
	require.NoError(t, os.MkdirAll(sessionDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "session-bad.json"), []byte(`{"id":"session-bad","directory":"/project"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "session-good.json"), []byte(`{"id":"session-good","directory":"/project"}`), 0o600))
	badDir := filepath.Join(root, "storage", "message", "session-bad")
	require.NoError(t, os.MkdirAll(badDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(badDir, "message.json"), []byte("invalid JSON"), 0o600))
	storage := createOpenCodeStorageFixture(t, root)
	storage.addMessage(t, "session-good", "message-good", "user", 1000, nil)
	storage.addTextPart(t, "session-good", "message-good", "part-good", "storage message", 1000)
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"unrelated"}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Equal(t, 1, stats.Failed)
	messages, err := database.GetAllMessages(t.Context(), "opencode:session-db")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "database message", messages[0].Content)
	messages, err = database.GetAllMessages(t.Context(), "opencode:session-good")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "storage message", messages[0].Content)
}

func TestAntigravityCLITitleRespectsExcludedHistoryWithOverlappingRoots(t *testing.T) {
	container := filepath.Join(t.TempDir(), ".t3", "userdata", "providers", "antigravity")
	root := filepath.Join(container, "inst-a", "antigravity-acp")
	path := filepath.Join(root, "conversations", dbtest.AntigravityTitleID+".db")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	createAntigravityCLIDisplayStepDB(t, path, "hello")
	dbtest.SetAntigravityTitle(t, root, "Original")
	archive := dbtest.OpenTestDB(t)
	config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {filepath.Dir(container), container}}, Machine: "host-a"}
	initial := sync.NewEngine(t.Context(), archive, config)
	require.Zero(t, initial.SyncAll(t.Context(), nil).Failed)
	initial.Close()
	session, err := archive.GetSessionFull(t.Context(), "antigravity-cli:"+dbtest.AntigravityTitleID)
	require.NoError(t, err)
	require.NotNil(t, session)
	require.Equal(t, new("Original"), session.SessionName)
	dbtest.SetAntigravityTitle(t, root, "Changed")
	cache := filepath.Join(root, "cache", "last_conversations.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(cache), 0o755))
	require.NoError(t, os.WriteFile(cache, []byte(`{}`), 0o600))
	config.ExcludeSourcePatterns = []string{filepath.Join("inst-a", "antigravity-acp", "cache", "last_conversations.json")}
	excluded := sync.NewEngine(t.Context(), archive, config)
	t.Cleanup(excluded.Close)
	require.Zero(t, excluded.SyncAll(t.Context(), nil).Failed)
	session, err = archive.GetSessionFull(t.Context(), "antigravity-cli:"+dbtest.AntigravityTitleID)
	require.NoError(t, err)
	require.Equal(t, new("Original"), session.SessionName)
}
