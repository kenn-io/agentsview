package sync_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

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

func TestSourceExclusionRemovalRechecksOlderFiles(t *testing.T) {
	env := &testEnv{db: dbtest.OpenTestDB(t), claudeDir: t.TempDir()}
	newEngine := func(patterns []string) *sync.Engine {
		e := sync.NewEngine(t.Context(), env.db, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {env.claudeDir}}, Machine: "local", ExcludeSourcePatterns: patterns})
		t.Cleanup(e.Close)
		return e
	}
	initial := testjsonl.NewSessionBuilder().AddClaudeUser(tsEarly, "First", "/workspace").String()
	updated := testjsonl.NewSessionBuilder().AddClaudeUser(tsEarly, "First", "/workspace").AddClaudeAssistant(tsEarlyS5, "Updated").String()
	path := env.writeClaudeSessionForProject(t, "/workspace", "old.jsonl", initial)
	require.Zero(t, newEngine(nil).SyncAll(t.Context(), nil).Failed)
	require.NoError(t, os.WriteFile(path, []byte(updated), 0o600))
	newPath := env.writeClaudeSessionForProject(t, "/workspace", "new.jsonl", initial)
	oldTime := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(path, oldTime, oldTime))
	require.NoError(t, os.Chtimes(newPath, oldTime, oldTime))
	require.Zero(t, newEngine([]string{"*.jsonl"}).SyncAll(t.Context(), nil).Failed)
	restored := newEngine(nil)
	require.Zero(t, restored.SyncAllSince(t.Context(), time.Now().Add(-time.Hour), nil).Failed)
	assertSessionMessageCount(t, env.db, "old", 2)
	assertSessionMessageCount(t, env.db, "new", 1)
}

func TestSourceExclusionOpenClawDatabaseLifecycle(t *testing.T) {
	root := t.TempDir()
	dbPath := createOpenClawSyncSQLiteFixture(t, root, "changed")
	database := dbtest.OpenTestDB(t)
	config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {root}}, Machine: "local"}
	allowed := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(allowed.Close)
	require.Zero(t, allowed.SyncAll(t.Context(), nil).Failed)
	assertMessageContent(t, database, "openclaw:main:changed", "hello", "old response")
	config.ExcludeSourcePatterns = []string{filepath.Base(dbPath)}
	excluded := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(excluded.Close)
	contents, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(dbPath, []byte("corrupt"), 0o600))
	require.Zero(t, excluded.SyncAll(t.Context(), nil).Failed)
	assertMessageContent(t, database, "openclaw:main:changed", "hello", "old response")
	require.NoError(t, os.WriteFile(dbPath, contents, 0o600))
	addOpenClawSyncSQLiteSession(t, dbPath, "new")
	resumed := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: config.AgentDirs, Machine: "local"})
	t.Cleanup(resumed.Close)
	require.Zero(t, resumed.SyncAll(t.Context(), nil).Failed)
	assertMessageContent(t, database, "openclaw:main:new", "hello", "old response")
}

func TestSourceExclusionOpenClawKeepsDatabaseHistory(t *testing.T) {
	for _, backup := range []bool{false, true} {
		for _, rebuild := range []bool{false, true} {
			t.Run(fmt.Sprintf("backup=%t/rebuild=%t", backup, rebuild), func(t *testing.T) {
				primaryRoot, otherRoot := t.TempDir(), t.TempDir()
				primary := createOpenClawSyncSQLiteFixture(t, primaryRoot, "duplicate")
				database := dbtest.OpenTestDB(t)
				config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenClaw: {primaryRoot, otherRoot}}, Machine: "local"}
				initial := sync.NewEngine(t.Context(), database, config)
				t.Cleanup(initial.Close)
				require.Zero(t, initial.SyncAll(t.Context(), nil).Failed)
				if backup {
					other := createOpenClawSyncSQLiteFixture(t, otherRoot, "duplicate")
					addOpenClawSyncSQLiteSession(t, other, "unique")
					updateOpenClawSyncSQLiteFixture(t, other, "backup response")
					require.NoError(t, os.WriteFile(primary+"-wal", nil, 0o600))
					config.ExcludeSourcePatterns = []string{filepath.Base(primary) + "-wal"}
				} else {
					path := filepath.Join(otherRoot, "main", "sessions", "duplicate.jsonl")
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
					require.NoError(t, os.WriteFile(path, []byte(`{"type":"session","version":3,"id":"duplicate","timestamp":"2026-09-22T10:00:00Z"}`+"\n"+`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"short copy"}}`+"\n"), 0o600))
					unique := filepath.Join(otherRoot, "main", "sessions", "unique.jsonl")
					require.NoError(t, os.WriteFile(unique, []byte(`{"type":"session","version":3,"id":"unique","timestamp":"2026-09-22T10:00:00Z"}`+"\n"+`{"type":"message","id":"m1","timestamp":"2026-09-22T10:00:01Z","message":{"role":"user","content":"unique"}}`+"\n"), 0o600))
					config.ExcludeSourcePatterns = []string{filepath.Base(primary)}
				}
				excluded := sync.NewEngine(t.Context(), database, config)
				t.Cleanup(excluded.Close)
				var stats sync.SyncStats
				if rebuild {
					stats = excluded.ResyncAll(t.Context(), nil)
				} else {
					stats = excluded.SyncAll(t.Context(), nil)
				}
				require.False(t, stats.Aborted, "%v", stats.Warnings)
				require.Zero(t, stats.Failed)
				assertMessageContent(t, database, "openclaw:main:duplicate", "hello", "old response")
				if backup {
					assertMessageContent(t, database, "openclaw:main:unique", "hello", "backup response")
				} else {
					assertMessageContent(t, database, "openclaw:main:unique", "unique")
				}
			})
		}
	}
}

func TestSourceExclusionKiroPreservesDatabaseAgainstLegacy(t *testing.T) {
	for _, pattern := range []string{"data.sqlite3"} {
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
			config.ExcludeSourcePatterns = []string{pattern}
			excluded := sync.NewEngine(t.Context(), database, config)
			t.Cleanup(excluded.Close)
			stats = excluded.SyncAll(t.Context(), nil)
			assert.Zero(t, stats.Failed)
			after, err := database.GetAllMessages(t.Context(), "kiro:overlap-session")
			require.NoError(t, err)
			assert.Equal(t, before, after)
			stats = excluded.ResyncAll(t.Context(), nil)
			require.False(t, stats.Aborted, "%v", stats.Warnings)
			after, err = database.GetAllMessages(t.Context(), "kiro:overlap-session")
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestSourceExclusionKiroJournalPreservesDatabaseAgainstBackup(t *testing.T) {
	primaryRoot, backupRoot := t.TempDir(), t.TempDir()
	primary := createKiroSQLiteDB(t, primaryRoot)
	primary.addSession(t, "/workspace", "overlap-session", readKiroSQLiteFixture(t, "overlap_payload.json"), 1779015600000, 1779015610000)
	database := dbtest.OpenTestDB(t)
	config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentKiro: {primaryRoot, backupRoot}}, Machine: "local"}
	initial := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(initial.Close)
	require.Zero(t, initial.SyncAll(t.Context(), nil).Failed)
	before, err := database.GetAllMessages(t.Context(), "kiro:overlap-session")
	require.NoError(t, err)
	require.NotEmpty(t, before)
	backup := createKiroSQLiteDB(t, backupRoot)
	backup.addSession(t, "/workspace", "overlap-session", readKiroSQLiteFixture(t, "standard_payload.json"), 1779015600000, 1779015620000)
	backup.addSession(t, "/workspace", "unique-session", readKiroSQLiteFixture(t, "standard_payload.json"), 1779015600000, 1779015620000)
	require.NoError(t, os.WriteFile(primary.path+"-wal", nil, 0o600))
	config.ExcludeSourcePatterns = []string{"data.sqlite3-wal"}
	excluded := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(excluded.Close)
	require.Zero(t, excluded.SyncAll(t.Context(), nil).Failed)
	after, err := database.GetAllMessages(t.Context(), "kiro:overlap-session")
	require.NoError(t, err)
	assert.Equal(t, before, after)
	unique, err := database.GetAllMessages(t.Context(), "kiro:unique-session")
	require.NoError(t, err)
	assert.NotEmpty(t, unique)
	stats := excluded.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)
	after, err = database.GetAllMessages(t.Context(), "kiro:overlap-session")
	require.NoError(t, err)
	require.Len(t, after, len(before))
	for i := range before {
		assert.Equal(t, before[i].Content, after[i].Content)
	}
}

func TestSourceExclusionOpenCodeFamilyJournalPreservesDatabaseAgainstBackup(t *testing.T) {
	for _, tc := range openCodeFamilySQLiteCases()[1:] {
		t.Run(tc.name, func(t *testing.T) {
			primaryRoot, backupRoot := t.TempDir(), t.TempDir()
			primary := createOpenCodeLikeDB(t, filepath.Join(primaryRoot, tc.dbName), tc.name)
			primary.addProject(t, "project-a", "/project-a")
			seedOpenCodeSQLiteTextSession(t, primary, "project-a", "session-a", 1000, 1000, "original", "original reply")
			database := dbtest.OpenTestDB(t)
			config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {primaryRoot, backupRoot}}, Machine: "local"}
			initial := sync.NewEngine(t.Context(), database, config)
			t.Cleanup(initial.Close)
			require.Zero(t, initial.SyncAll(t.Context(), nil).Failed)
			backup := createOpenCodeLikeDB(t, filepath.Join(backupRoot, tc.dbName), tc.name)
			backup.addProject(t, "project-a", "/project-a")
			seedOpenCodeSQLiteTextSession(t, backup, "project-a", "session-a", 1000, 2000, "backup", "backup reply")
			require.NoError(t, os.WriteFile(filepath.Join(primaryRoot, tc.dbName+"-wal"), nil, 0o600))
			config.ExcludeSourcePatterns = []string{tc.dbName + "-wal"}
			excluded := sync.NewEngine(t.Context(), database, config)
			t.Cleanup(excluded.Close)
			require.Zero(t, excluded.SyncAll(t.Context(), nil).Failed)
			assertMessageContent(t, database, tc.prefix+"session-a", "original", "original reply")
		})
	}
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

func TestSourceExcludedOpenCodeDatabaseKeepsDuplicateOnRebuild(t *testing.T) {
	for _, rebuild := range []bool{false, true} {
		t.Run(fmt.Sprintf("rebuild=%t", rebuild), func(t *testing.T) {
			root := t.TempDir()
			primary := createOpenCodeDB(t, root)
			primary.addProject(t, "project-a", "/project-a")
			primary.addSession(t, "session-a", "project-a", 1000, 1000)
			primary.addMessage(t, "message-a", "session-a", "user", 1000)
			primary.addTextPart(t, "part-a", "session-a", "message-a", "original", 1000)
			database := dbtest.OpenTestDB(t)
			config := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}}, Machine: "local"}
			initial := sync.NewEngine(t.Context(), database, config)
			t.Cleanup(initial.Close)
			require.Zero(t, initial.SyncAll(t.Context(), nil).Failed)
			channel := createOpenCodeLikeDB(t, filepath.Join(root, "opencode-local.db"), "opencode")
			channel.addProject(t, "project-a", "/project-a")
			channel.addSession(t, "session-a", "project-a", 1000, 2000)
			channel.addMessage(t, "message-a", "session-a", "user", 1000)
			channel.addTextPart(t, "part-a", "session-a", "message-a", "shorter copy", 1000)
			channel.addSession(t, "session-b", "project-a", 1000, 2000)
			channel.addMessage(t, "message-b", "session-b", "user", 1000)
			channel.addTextPart(t, "part-b", "session-b", "message-b", "unique", 1000)
			config.ExcludeSourcePatterns = []string{"opencode.db"}
			excluded := sync.NewEngine(t.Context(), database, config)
			t.Cleanup(excluded.Close)
			var stats sync.SyncStats
			if rebuild {
				stats = excluded.ResyncAll(t.Context(), nil)
			} else {
				stats = excluded.SyncAll(t.Context(), nil)
			}
			require.Zero(t, stats.Failed)
			messages, err := database.GetAllMessages(t.Context(), "opencode:session-a")
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "original", messages[0].Content)
			assertSessionMessageCount(t, database, "opencode:session-b", 1)
		})
	}
}
