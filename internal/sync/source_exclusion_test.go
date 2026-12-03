package sync

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestSourceExcluded(t *testing.T) {
	if filepath.Separator != '\\' {
		root := t.TempDir()
		assert.True(t, sourceShouldExcludeForRoot([]string{`\[`}, filepath.Join(root, "[", "session.jsonl"), root))
		assert.False(t, sourceShouldExcludeForRoot([]string{`\[`}, filepath.Join(root, "other", "session.jsonl"), root))
	}
	rootDir := t.TempDir()
	pattern := "events.jsonl"
	assert.True(t, sourceShouldExcludeForRoot([]string{pattern}, filepath.Join(rootDir, "events.jsonl"), rootDir))
	assert.True(t, sourceShouldExcludeForRoot([]string{pattern}, filepath.Join(rootDir, "events.jsonl", "child"), rootDir))
	root := filepath.Join(string(filepath.Separator), "sessions")
	engine := &Engine{excludeSourcePatterns: []string{"scratch", "*.tmp.jsonl", filepath.Join("project", "hidden.jsonl")}}
	engine.sourceSet.Store(newEngineSources(nil, SourceConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}))
	for _, tc := range []struct {
		name, path string
		want       bool
	}{
		{"component", filepath.Join(root, "scratch", "a.jsonl"), true},
		{"filename", filepath.Join(root, "project", "a.tmp.jsonl"), true},
		{"relative", filepath.Join(root, "project", "hidden.jsonl"), true},
		{"relative ancestor", filepath.Join(root, "project", "hidden.jsonl", "a.jsonl"), true},
		{"root ignored", root, false},
		{"s3", "s3://bucket/scratch/a.jsonl", false},
		{"fallback", filepath.Join(string(filepath.Separator), "other", "a.tmp.jsonl"), true},
		{"fallback ignores parent", filepath.Join(string(filepath.Separator), "scratch", "a.jsonl"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, engine.sourceExcluded(t.Context(), parser.DiscoveredFile{Path: tc.path, Agent: parser.AgentClaude}))
		})
	}
}

func TestExcludedStoredSourcePreservesDuplicateAcrossProviders(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentHermes, parser.AgentAugureDesktop, parser.AgentOmnigent} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "state.db")
			require.NoError(t, os.WriteFile(path, nil, 0o600))
			require.NoError(t, os.WriteFile(path+"-wal", nil, 0o600))
			database := openTestDB(t)
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "session-a", Agent: string(agent), Machine: "local", Project: "project", FilePath: &path}))
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"state.db-wal"}})
			t.Cleanup(engine.Close)
			_, _, verdict, err := engine.prepareSessionWriteContext(t.Context(), pendingWrite{sess: parser.ParsedSession{ID: "session-a", Agent: agent, Machine: "local", Project: "project"}}, nil)
			require.NoError(t, err)
			assert.Equal(t, sessionWritePreserved, verdict)
		})
	}
}

func TestCheckPathSourceExcludedUsesOwningProvider(t *testing.T) {
	root := t.TempDir()
	antigravityRoot := filepath.Join(root, "antigravity")
	path := filepath.Join(antigravityRoot, "conversations", "4a8f63f6-7626-4416-a874-fc7bd2c3f005.db")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	database := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGemini: {root}, parser.AgentAntigravity: {antigravityRoot}}, Machine: "local", ExcludeSourcePatterns: []string{filepath.Join("antigravity", "conversations", filepath.Base(path))}}
	engine := NewEngine(t.Context(), database, config)
	t.Cleanup(engine.Close)
	excluded, err := engine.CheckPathSourceExcluded(t.Context(), path)
	require.NoError(t, err)
	assert.False(t, excluded)
	config.ExcludeSourcePatterns = []string{filepath.Join("conversations", filepath.Base(path))}
	engine = NewEngine(t.Context(), database, config)
	t.Cleanup(engine.Close)
	excluded, err = engine.CheckPathSourceExcluded(t.Context(), path)
	require.NoError(t, err)
	assert.True(t, excluded)
	claudeRoot := t.TempDir()
	claudePath := filepath.Join(claudeRoot, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(claudePath), 0o700))
	require.NoError(t, os.WriteFile(claudePath, nil, 0o600))
	claude := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {claudeRoot}}, Machine: "local", ExcludeSourcePatterns: []string{"*.jsonl"}})
	t.Cleanup(claude.Close)
	excluded, err = claude.CheckPathSourceExcluded(t.Context(), claudePath)
	require.NoError(t, err)
	assert.True(t, excluded)
}

func TestCheckPathSourceExcludedDoesNotConsumeDatabaseChanges(t *testing.T) {
	for _, tc := range []struct {
		name    string
		agent   parser.AgentType
		setup   func(*testing.T) (string, string, *sql.DB)
		update  string
		session string
	}{
		{"goose", parser.AgentGoose, writeSyncGooseDB, `INSERT INTO messages (message_id, session_id, role, content_json, created_timestamp, timestamp, metadata_json) VALUES ('next', 'session-001', 'user', '[{"type":"text","text":"Updated"}]', 1700000002, '2023-11-14 22:13:22', '{}')`, "goose:session-001"},
		{"crush", parser.AgentCrush, writeSyncCrushDB, `INSERT INTO messages (id, session_id, role, parts, created_at, updated_at) VALUES ('next', 'sess-001', 'user', '[{"type":"text","data":{"text":"Updated"}}]', 1789094000, 1789094000); UPDATE sessions SET message_count = 3 WHERE id = 'sess-001'`, "crush:sess-001"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, path, source := tc.setup(t)
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"unrelated"}})
			t.Cleanup(engine.Close)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			_, err := source.ExecContext(t.Context(), tc.update)
			require.NoError(t, err)
			excluded, err := engine.CheckPathSourceExcluded(t.Context(), path)
			require.NoError(t, err)
			require.False(t, excluded)
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
			messages, err := database.GetAllMessages(t.Context(), tc.session)
			require.NoError(t, err)
			require.Len(t, messages, 3)
			assert.Equal(t, "Updated", messages[2].Content)
		})
	}
}

func TestSourceExcludedNestedRootsUseClosestRoot(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	path := filepath.Join(nested, "project", "session.jsonl")
	engine := &Engine{excludeSourcePatterns: []string{filepath.Join("project", "session.jsonl")}}
	engine.sourceSet.Store(newEngineSources(nil, SourceConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root, nested}}}))
	assert.True(t, engine.sourceExcluded(t.Context(), parser.DiscoveredFile{Path: path, Agent: parser.AgentClaude}))
}

func TestSourceExcludedVisualStudioCopilotTraceFolder(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "20260611T145205_aaaa1111_VSGitHubCopilot_traces.jsonl")
	second := filepath.Join(root, "20260612T145205_bbbb2222_VSGitHubCopilot_traces.jsonl")
	require.NoError(t, os.WriteFile(first, nil, 0o600))
	require.NoError(t, os.WriteFile(second, nil, 0o600))
	engine := &Engine{excludeSourcePatterns: []string{filepath.Base(first)}}
	engine.sourceSet.Store(newEngineSources(nil, SourceConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentVSCopilot: {root}}}))
	assert.True(t, engine.sourceExcluded(t.Context(), parser.DiscoveredFile{Agent: parser.AgentVSCopilot, Path: second}))
	provider, ok := parser.NewProvider(parser.AgentVSCopilot, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(engine.parsePolicyContext(t.Context()))
	require.NoError(t, err)
	require.Len(t, sources, 2)
	for _, source := range sources {
		assert.True(t, engine.sourceExcluded(t.Context(), parser.DiscoveredFile{Agent: parser.AgentVSCopilot, Path: source.DisplayPath}))
	}
}

func TestSourceExcludedVisualStudioCopilotCacheIsPerPass(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "20260611T145205_aaaa1111_VSGitHubCopilot_traces.jsonl")
	second := filepath.Join(root, "20260612T145205_bbbb2222_VSGitHubCopilot_traces.jsonl")
	require.NoError(t, os.WriteFile(first, nil, 0o600))
	require.NoError(t, os.WriteFile(second, nil, 0o600))
	engine := &Engine{excludeSourcePatterns: []string{filepath.Base(first)}}
	engine.sourceSet.Store(newEngineSources(nil, SourceConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentVSCopilot: {root}}}))
	ctx := engine.parsePolicyContext(t.Context())
	file := parser.DiscoveredFile{Agent: parser.AgentVSCopilot, Path: second}
	assert.True(t, engine.sourceExcluded(ctx, file))
	require.NoError(t, os.Remove(first))
	assert.True(t, engine.sourceExcluded(ctx, file))
	assert.False(t, engine.sourceExcluded(engine.parsePolicyContext(t.Context()), file))
}

func TestSourceExcludedDevinDatabasePreservesArchive(t *testing.T) {
	blocked, healthy := t.TempDir(), t.TempDir()
	writeProcessProviderDevinFixture(t, blocked, "session-001", "old", 1700000000, 1700000005)
	writeProcessProviderDevinFixture(t, healthy, "session-002", "healthy", 1700000000, 1700000005)
	database := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentDevin: {blocked, healthy}}, Machine: "local"}
	initial := NewEngine(t.Context(), database, config)
	t.Cleanup(initial.Close)
	assert.Zero(t, initial.SyncAll(t.Context(), nil).Failed)
	dbPath := filepath.Join(blocked, "cli", "sessions.db")
	original, err := os.ReadFile(dbPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(dbPath, []byte("corrupt"), 0o600))
	require.NoError(t, os.WriteFile(dbPath+"-wal", []byte("corrupt"), 0o600))
	config.ExcludeSourcePatterns = []string{"sessions.db-wal"}
	excluded := NewEngine(t.Context(), database, config)
	t.Cleanup(excluded.Close)
	stats := excluded.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	for _, id := range []string{"devin:session-001", "devin:session-002"} {
		session, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.NotNil(t, session)
	}
	require.NoError(t, os.WriteFile(dbPath, original, 0o600))
	require.NoError(t, os.Remove(dbPath+"-wal"))
	writeProcessProviderDevinTranscript(t, filepath.Join(blocked, "cli", "transcripts", "session-001.json"), "new reply")
	source, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = source.ExecContext(t.Context(), "UPDATE sessions SET last_activity_at = 1700000010 WHERE id = 'session-001'")
	require.NoError(t, err)
	require.NoError(t, source.Close())
	config.ExcludeSourcePatterns = nil
	resumed := NewEngine(t.Context(), database, config)
	t.Cleanup(resumed.Close)
	require.Zero(t, resumed.SyncAll(t.Context(), nil).Failed)
	messages, err := database.GetAllMessages(t.Context(), "devin:session-001")
	require.NoError(t, err)
	require.NotEmpty(t, messages)
	assert.Contains(t, messages[len(messages)-1].Content, "new reply")
}

func TestSourceExclusionDoesNotMatchDevinSideFile(t *testing.T) {
	root := t.TempDir()
	writeProcessProviderDevinFixture(t, root, "session-001", "hello", 1700000000, 1700000005)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentDevin: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"transcripts"}})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	session, err := database.GetSession(t.Context(), "devin:session-001")
	require.NoError(t, err)
	assert.NotNil(t, session)
}

func TestSourceExcludedContainersKeepArchivedSessions(t *testing.T) {
	for _, tc := range []struct {
		agent parser.AgentType
		path  string
	}{
		{parser.AgentZed, filepath.Join("threads", "threads.db")},
		{parser.AgentShelley, "shelley.db"},
		{parser.AgentCursorIDE, "state.vscdb"},
		{parser.AgentTrae, filepath.Join("workspaceStorage", "workspace", "state.vscdb")},
		{parser.AgentWindsurf, filepath.Join("workspaceStorage", "workspace", "state.vscdb")},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, tc.path)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte("corrupt database"), 0o600))
			database := openTestDB(t)
			id := string(tc.agent) + ":archived"
			storedPath := path + "#archived"
			require.NoError(t, database.UpsertSessionWithMessages(t.Context(), db.Session{ID: id, Agent: string(tc.agent), Project: "project", Machine: "local", FilePath: &storedPath}, []db.Message{{SessionID: id, Role: "user", Content: "saved"}}))
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", ExcludeSourcePatterns: []string{filepath.Base(path)}})
			t.Cleanup(engine.Close)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			messages, err := database.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			assert.Equal(t, "saved", messages[0].Content)
		})
	}
}

func TestSourceExcludedCrushLifecycle(t *testing.T) {
	t.Parallel()
	root, _, source := writeSyncCrushDB(t)
	database := openTestDB(t)
	newEngine := func(patterns []string) *Engine {
		engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCrush: {root}}, Machine: "local", ExcludeSourcePatterns: patterns})
		t.Cleanup(engine.Close)
		return engine
	}
	engine := newEngine(nil)
	engine.SyncAll(t.Context(), nil)
	messages, err := database.GetAllMessages(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	insertSyncCrushMessage(t, source, "msg-next", "user", `[{"type":"text","data":{"text":"Next"}}]`, 1789093800, "")
	engine = newEngine([]string{"crush.db"})
	engine.SyncAll(t.Context(), nil)
	require.ErrorIs(t, engine.SyncSingleSessionContext(t.Context(), "crush:sess-001"), ErrSourceExcluded)
	require.NoError(t, engine.ReconcileProviderRoots(t.Context(), parser.AgentCrush, []string{root}))
	messages, err = database.GetAllMessages(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	stats := engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)
	messages, err = database.GetAllMessages(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	require.Len(t, messages, 2)
	engine = newEngine(nil)
	engine.SyncAll(t.Context(), nil)
	messages, err = database.GetAllMessages(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	assert.Len(t, messages, 3)
	t.Run("SourceExcludedCrushFileRootRefresh", func(t *testing.T) {
		t.Parallel()
		_, path, source := writeSyncCrushDB(t)
		database := openTestDB(t)
		config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCrush: {path}}, Machine: "local"}
		engine := NewEngine(t.Context(), database, config)
		t.Cleanup(engine.Close)
		engine.SyncAll(t.Context(), nil)
		insertSyncCrushMessage(t, source, "msg-next", "user", `[{"type":"text","data":{"text":"Next"}}]`, 1789093800, "")
		config.ExcludeSourcePatterns = []string{"crush.db"}
		excluded := NewEngine(t.Context(), database, config)
		t.Cleanup(excluded.Close)
		require.ErrorIs(t, excluded.SyncSingleSessionContext(t.Context(), "crush:sess-001"), ErrSourceExcluded)
		messages, err := database.GetAllMessages(t.Context(), "crush:sess-001")
		require.NoError(t, err)
		assert.Len(t, messages, 2)
	})
}

func TestSourceExcludedCrushWAL(t *testing.T) {
	root, path, source := writeSyncCrushDB(t)
	_, err := source.ExecContext(t.Context(), `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; DELETE FROM messages; DELETE FROM sessions; PRAGMA wal_checkpoint(TRUNCATE);`)
	require.NoError(t, err)
	_, err = source.ExecContext(t.Context(), `INSERT INTO sessions (id, title, created_at, updated_at, prompt_tokens, completion_tokens, cost) VALUES ('sess-001','test',1000,1000,0,0,0)`)
	require.NoError(t, err)
	insertSyncCrushMessage(t, source, "msg-wal", "user", `[{"type":"text","data":{"text":"WAL content"}}]`, 1000, "")
	info, err := os.Stat(path + "-wal")
	require.NoError(t, err)
	require.Greater(t, info.Size(), int64(32))
	database := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCrush: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"crush.db-wal"}}
	excluded := NewEngine(t.Context(), database, config)
	t.Cleanup(excluded.Close)
	stats := excluded.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	session, err := database.GetSession(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	assert.Nil(t, session)
	config.ExcludeSourcePatterns = nil
	allowed := NewEngine(t.Context(), database, config)
	t.Cleanup(allowed.Close)
	allowed.SyncAll(t.Context(), nil)
	messages, err := database.GetAllMessages(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, "WAL content", messages[0].Content)
	assert.Zero(t, excluded.SourceMtime(t.Context(), "crush:sess-001"))
}

func TestSourceExcludedMixedDatabases(t *testing.T) {
	t.Parallel()
	crushRoot, _, _ := writeSyncCrushDB(t)
	gooseRoot, _, _ := writeSyncGooseDB(t)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCrush: {crushRoot}, parser.AgentGoose: {gooseRoot}},
		Machine:   "local", ExcludeSourcePatterns: []string{"crush.db"},
	})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	crush, err := database.GetSession(t.Context(), "crush:sess-001")
	require.NoError(t, err)
	assert.Nil(t, crush)
	goose, err := database.GetSession(t.Context(), "goose:session-001")
	require.NoError(t, err)
	assert.NotNil(t, goose)
}

func TestExcludedFreebuffStoredSourceUsesCodebuffRoots(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "project", "hidden.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	database := openTestDB(t)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "session-a", Agent: string(parser.AgentFreebuff), Machine: "local", Project: "project", FilePath: &path}))
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodebuff: {root}}, Machine: "local", ExcludeSourcePatterns: []string{filepath.Join("project", "hidden.jsonl")}})
	t.Cleanup(engine.Close)
	_, _, verdict, err := engine.prepareSessionWriteContext(t.Context(), pendingWrite{sess: parser.ParsedSession{ID: "session-a", Agent: parser.AgentFreebuff, Machine: "local", Project: "project"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, sessionWritePreserved, verdict)
}

func TestDedupeClaudeIgnoresExcludedDuplicates(t *testing.T) {
	root := t.TempDir()
	included := filepath.Join(root, "a", "shared.jsonl")
	excluded := filepath.Join(root, "scratch", "shared.jsonl")
	for path, body := range map[string]string{included: "{}\n", excluded: "{}\n{}\n{}\n{}\n"} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"scratch"}})
	t.Cleanup(engine.Close)
	got := engine.dedupeClaudeDiscoveredFiles(t.Context(), []parser.DiscoveredFile{
		{Agent: parser.AgentClaude, Path: excluded},
		{Agent: parser.AgentClaude, Path: included},
	})
	require.Len(t, got, 1)
	assert.Equal(t, included, got[0].Path)
}

func TestDropExcludedDuplicatesKeepsIncludedCodexCopy(t *testing.T) {
	root := t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e5"
	dated := filepath.Join(root, "2026", "06", "11", "rollout-2026-06-11T12-44-06-"+uuid+".jsonl")
	flat := filepath.Join(root, "rollout-2026-06-11T12-44-06-"+uuid+".jsonl")
	other := filepath.Join(root, "2026", "06", "12", "rollout-2026-06-12T12-44-06-019eb791-cf7d-75c1-8439-9ed74c1229e6.jsonl")
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"2026"}})
	t.Cleanup(engine.Close)
	got := engine.dropExcludedDuplicates(t.Context(), []parser.DiscoveredFile{
		{Agent: parser.AgentCodex, Path: dated},
		{Agent: parser.AgentCodex, Path: flat},
		{Agent: parser.AgentCodex, Path: other},
	})
	require.Len(t, got, 2)
	assert.Equal(t, flat, got[0].Path)
	assert.Equal(t, other, got[1].Path)
}

func TestClassifyPathsDropsExcludedCodexDuplicate(t *testing.T) {
	liveRoot, archivedRoot := t.TempDir(), t.TempDir()
	uuid := "019eb791-cf7d-75c1-8439-9ed74c1229e5"
	name := "rollout-2026-06-11T12-44-06-" + uuid + ".jsonl"
	dated := filepath.Join(liveRoot, "2026", "06", "11", name)
	flat := filepath.Join(archivedRoot, name)
	body := `{"timestamp":"2026-06-11T12:44:06Z","type":"session_meta","payload":{"id":"` + uuid + `","cwd":"/work","originator":"codex_cli_rs"}}` + "\n"
	for _, path := range []string{dated, flat} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	engine := NewEngine(t.Context(), openTestDB(t), EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {liveRoot, archivedRoot}}, Machine: "local", ExcludeSourcePatterns: []string{"2026"}})
	t.Cleanup(engine.Close)
	files, err := engine.classifyPaths(t.Context(), []string{dated, flat})
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, flat, files[0].Path)
}
