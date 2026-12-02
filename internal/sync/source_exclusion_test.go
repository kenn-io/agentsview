package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestSourceExcludedEscapedBracketFromConfig(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("backslash is a path separator")
	}
	dir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(`sync_exclude_source_patterns = ["\\["]`), 0o600))
	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	require.Equal(t, []string{`\[`}, cfg.SyncExcludeSourcePatterns)
	root := t.TempDir()
	assert.True(t, sourceShouldExcludeForRoot(cfg.SyncExcludeSourcePatterns, filepath.Join(root, "[", "session.jsonl"), root))
	assert.False(t, sourceShouldExcludeForRoot(cfg.SyncExcludeSourcePatterns, filepath.Join(root, "other", "session.jsonl"), root))
}

func TestSourceExcluded(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "sessions")
	engine := &Engine{excludeSourcePatterns: []string{"scratch", "*.tmp.jsonl", filepath.Join("project", "hidden.jsonl")}}
	engine.sourceSet.Store(newEngineSources(nil, SourceConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}}, nil))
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

func TestSourceExcludedDatabaseJournals(t *testing.T) {
	for _, tc := range []struct {
		name     string
		agent    parser.AgentType
		database string
	}{
		{"kiro", parser.AgentKiro, "data.sqlite3"},
		{"devin", parser.AgentDevin, "sessions.db"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, tc.database)
			require.NoError(t, os.WriteFile(path+"-wal", []byte("journal"), 0o600))
			engine := &Engine{excludeSourcePatterns: []string{tc.database + "-wal"}}
			engine.sourceSet.Store(newEngineSources(nil, SourceConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}}, nil))
			assert.True(t, engine.sourceExcluded(t.Context(), parser.DiscoveredFile{Path: parser.VirtualSourcePath(path, "session"), Agent: tc.agent}))
		})
	}
}

func TestSourceExcludedFileRoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "crush.db")
	engine := &Engine{excludeSourcePatterns: []string{"crush.db"}}
	engine.sourceSet.Store(newEngineSources(nil, SourceConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCrush: {path}}}, nil))
	assert.True(t, engine.sourceExcluded(t.Context(), parser.DiscoveredFile{Path: path + "#session", Agent: parser.AgentCrush}))
}

func TestSourceExcludedExpandedRoot(t *testing.T) {
	root := t.TempDir()
	leaf := filepath.Join(root, "scratch", "conversations")
	path := filepath.Join(leaf, "session.jsonl")
	engine := &Engine{excludeSourcePatterns: []string{"scratch"}}
	engine.sourceSet.Store(newEngineSources(nil, SourceConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravityCLI: {root}}}, nil))
	source := parser.SourceRef{ConfiguredRoot: leaf}
	assert.True(t, engine.sourceExcluded(t.Context(), parser.DiscoveredFile{Path: path, Agent: parser.AgentAntigravityCLI, ProviderSource: &source}))
	assert.True(t, engine.constructionSourceExcluded(parser.AgentAntigravityCLI, leaf, path))
}

func TestSourceExcludedLiteralHashDirectory(t *testing.T) {
	root := t.TempDir()
	engine := &Engine{excludeSourcePatterns: []string{"*.jsonl"}}
	engine.sourceSet.Store(newEngineSources(nil, SourceConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentPi: {root}, parser.AgentKiro: {root}}}, nil))
	for _, agent := range []parser.AgentType{parser.AgentPi, parser.AgentKiro} {
		path := filepath.Join(root, "project#scratch", "private.jsonl")
		assert.True(t, engine.sourceExcluded(t.Context(), parser.DiscoveredFile{Path: path, Agent: agent}))
	}
}

func TestSourceExcludedDevinTranscript(t *testing.T) {
	root := t.TempDir()
	writeProcessProviderDevinFixture(t, root, "session-001", "hello", 1700000000, 1700000005)
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentDevin: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"transcripts"}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	session, err := database.GetSession(t.Context(), "devin:session-001")
	require.NoError(t, err)
	assert.Nil(t, session)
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
}

func TestSourceExcludedCodexIndexOutsideRoot(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	dir := filepath.Join(root, "2026", "06", "21")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	id := "11111111-2222-3333-4444-555555555555"
	path := filepath.Join(dir, "rollout-2026-06-21T18-59-38-"+id+".jsonl")
	content := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(id, "/workspace", "user", "2026-06-21T18:59:38Z"), testjsonl.CodexMsgJSON("user", "hello", "2026-06-21T18:59:39Z"))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	index := filepath.Join(home, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(index, []byte(`{"id":"`+id+`","thread_name":"private"}`+"\n"), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", ExcludeSourcePatterns: []string{parser.CodexSessionIndexFilename}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Skipped)
	session, err := database.GetSession(t.Context(), "codex:"+id)
	require.NoError(t, err)
	assert.Nil(t, session)
	assert.Empty(t, engine.classifyCodexIndexPath(t.Context(), index))
}

func TestSourceExcludedCodexRunMetadata(t *testing.T) {
	home := filepath.Join(t.TempDir(), ".codex-run-v1-test")
	root := filepath.Join(home, "sessions")
	dir := filepath.Join(root, "2026", "06", "21")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	id := "11111111-2222-3333-4444-555555555555"
	path := filepath.Join(dir, "rollout-2026-06-21T18-59-38-"+id+".jsonl")
	content := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(id, "/workspace", "user", "2026-06-21T18:59:38Z"), testjsonl.CodexMsgJSON("user", "hello", "2026-06-21T18:59:39Z"))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, parser.CodexRunMetadataFilename), []byte(`{"label":"private"}`), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", ExcludeSourcePatterns: []string{parser.CodexRunMetadataFilename}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Skipped)
	session, err := database.GetSession(t.Context(), "codex:"+id)
	require.NoError(t, err)
	assert.Nil(t, session)
}

func TestSourceExcludedDirectoryPattern(t *testing.T) {
	root := t.TempDir()
	pattern := "events.jsonl" + string(filepath.Separator)
	assert.False(t, sourceShouldExcludeForRoot([]string{pattern}, filepath.Join(root, "events.jsonl"), root))
	assert.True(t, sourceShouldExcludeForRoot([]string{pattern}, filepath.Join(root, "events.jsonl", "child"), root))
}

func TestSourceExcludedClaudeSubagentMetadata(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "project", "parent", "subagents")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	body := testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "hello").AddClaudeAssistant("2024-01-01T00:00:01Z", "done").String()
	for _, name := range []string{"private", "public"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "agent-"+name+".jsonl"), []byte(body), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "agent-"+name+".meta.json"), []byte(`{"description":"`+name+` title"}`), 0o600))
	}
	database := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"agent-private.meta.json"}}
	engine := NewEngine(t.Context(), database, config)
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	private, err := database.GetSession(t.Context(), "agent-private")
	require.NoError(t, err)
	assert.Nil(t, private)
	public, err := database.GetSession(t.Context(), "agent-public")
	require.NoError(t, err)
	require.NotNil(t, public)
	name, found, err := database.GetSessionName(t.Context(), "agent-public")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "public title", name)
	config.ExcludeSourcePatterns = nil
	again := NewEngine(t.Context(), database, config)
	t.Cleanup(again.Close)
	again.SyncAll(t.Context(), nil)
	private, err = database.GetSession(t.Context(), "agent-private")
	require.NoError(t, err)
	require.NotNil(t, private)
	name, found, err = database.GetSessionName(t.Context(), "agent-private")
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, "private title", name)
}

func TestProcessFileChecksUnchangedProviderSourceOnce(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	content := testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "hello").String()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	provider, ok := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	checks := 0
	sources[0].ContentPaths = func(context.Context) ([]string, error) { checks++; return nil, nil }
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"unrelated"}})
	t.Cleanup(engine.Close)
	result := engine.processFile(t.Context(), parser.DiscoveredFile{Agent: parser.AgentClaude, Path: path, ProviderSource: &sources[0], ProviderProcess: true})
	require.NoError(t, result.err)
	assert.Equal(t, 1, checks)
}

func TestSourceExclusionClaudeUnreferencedSidecar(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	path := filepath.Join(project, "session-a.jsonl")
	sidecar := filepath.Join(project, "session-a", "tool-results", "scratch.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
	require.NoError(t, os.WriteFile(sidecar, []byte("unreferenced"), 0o600))
	content := testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "hello").AddClaudeAssistant("2024-01-01T00:00:01Z", "done").String()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"scratch.txt"}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	session, err := database.GetSession(t.Context(), "session-a")
	require.NoError(t, err)
	require.NotNil(t, session)
}

func TestSourceExclusionClaudeMappedSidecar(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	path := filepath.Join(project, "session-a.jsonl")
	sidecar := filepath.Join(project, "session-a", "tool-results", "result.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
	require.NoError(t, os.WriteFile(sidecar, []byte("saved output"), 0o600))
	remote := "/remote/tool-results/result.txt"
	content := `{"type":"user","sessionId":"session-a","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":[{"type":"tool_result","content":"preview"}]},"toolUseResult":{"persistedOutputPath":"` + remote + `"}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"result.txt"}, StoredPathResolver: func(path string) (string, bool) {
		return sidecar, path == "local:"+remote
	}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	session, err := database.GetSession(t.Context(), "session-a")
	require.NoError(t, err)
	assert.Nil(t, session)
}

func TestSourceExclusionCodeBuddyCatalog(t *testing.T) {
	home := t.TempDir()
	catalog, err := sql.Open("sqlite3", filepath.Join(home, "codebuddy.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = catalog.Close() })
	_, err = catalog.ExecContext(t.Context(), `CREATE TABLE conversations (id TEXT PRIMARY KEY, title TEXT, custom_title TEXT, runtime_session_id TEXT); INSERT INTO conversations VALUES ('conversation', 'private catalog title', NULL, 'run-a')`)
	require.NoError(t, err)
	path := filepath.Join(home, "projects", "project", "run-a.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"sessionId":"run-a","content":"Hello"}`+"\n"), 0o600))
	database := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodeBuddy: {home}}, Machine: "local", ExcludeSourcePatterns: []string{"codebuddy.db"}}
	engine := NewEngine(t.Context(), database, config)
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	session, err := database.GetSession(t.Context(), "codebuddy:run-a")
	require.NoError(t, err)
	assert.Nil(t, session)
	config.ExcludeSourcePatterns = nil
	allowed := NewEngine(t.Context(), database, config)
	t.Cleanup(allowed.Close)
	allowed.SyncAll(t.Context(), nil)
	session, err = database.GetSession(t.Context(), "codebuddy:run-a")
	require.NoError(t, err)
	require.NotNil(t, session)
	require.NotNil(t, session.DisplayName)
	assert.Equal(t, "private catalog title", *session.DisplayName)
}

func TestSourceExcludedClaudeFormatProviderSymlink(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentQoder, parser.AgentIcodemate} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			project := filepath.Join(root, "project")
			sidecar := filepath.Join(project, "session-a", "tool-results", "secret.txt")
			require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
			target := filepath.Join(t.TempDir(), "output.txt")
			require.NoError(t, os.WriteFile(target, []byte("private tool result"), 0o600))
			if err := os.Symlink(target, sidecar); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			resultPath, err := json.Marshal(sidecar)
			require.NoError(t, err)
			content, err := json.Marshal("<persisted-output>\nFull output saved to: " + sidecar + "\n</persisted-output>")
			require.NoError(t, err)
			transcript := `{"type":"user","sessionId":"session-a","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"hello"}}` + "\n" +
				`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"cat"}}]}}` + "\n" +
				`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + string(content) + `}]},"toolUseResult":{"persistedOutputPath":` + string(resultPath) + `}}` + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(project, "session-a.jsonl"), []byte(transcript), 0o600))
			database := openTestDB(t)
			config := EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"secret.txt"}}
			engine := NewEngine(t.Context(), database, config)
			t.Cleanup(engine.Close)
			engine.SyncAll(t.Context(), nil)
			id := string(agent) + ":session-a"
			session, err := database.GetSession(t.Context(), id)
			require.NoError(t, err)
			assert.Nil(t, session)
			config.ExcludeSourcePatterns = nil
			allowed := NewEngine(t.Context(), database, config)
			t.Cleanup(allowed.Close)
			allowed.SyncAll(t.Context(), nil)
			messages, err := database.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, messages, 2)
			require.Len(t, messages[1].ToolCalls, 1)
			assert.Contains(t, messages[1].ToolCalls[0].ResultContent, "private tool result")
		})
	}
}

func TestSourceExclusionCodeBuddySymlinkSidecar(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, "projects", "project")
	sidecar := filepath.Join(project, "run-a", "tool-results", "secret.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
	target := filepath.Join(t.TempDir(), "output.txt")
	require.NoError(t, os.WriteFile(target, []byte("private tool result"), 0o600))
	if err := os.Symlink(target, sidecar); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	output, err := json.Marshal("<persisted-output>\nFull output saved to: " + sidecar + "\n</persisted-output>")
	require.NoError(t, err)
	transcript := `{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"sessionId":"run-a","content":"Hello"}` + "\n" +
		`{"id":"c1","parentId":"u1","type":"function_call","name":"Bash","callId":"call-1","arguments":"{}","timestamp":1793000000002}` + "\n" +
		`{"id":"r1","parentId":"c1","type":"function_call_result","name":"Bash","callId":"call-1","output":` + string(output) + `,"timestamp":1793000000003}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, "run-a.jsonl"), []byte(transcript), 0o600))
	database := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodeBuddy: {home}}, Machine: "local", ExcludeSourcePatterns: []string{"secret.txt"}}
	engine := NewEngine(t.Context(), database, config)
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	session, err := database.GetSession(t.Context(), "codebuddy:run-a")
	require.NoError(t, err)
	assert.Nil(t, session)
	config.ExcludeSourcePatterns = nil
	allowed := NewEngine(t.Context(), database, config)
	t.Cleanup(allowed.Close)
	allowed.SyncAll(t.Context(), nil)
	messages, err := database.GetAllMessages(t.Context(), "codebuddy:run-a")
	require.NoError(t, err)
	found := false
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			found = found || strings.Contains(call.ResultContent, "private tool result")
		}
	}
	assert.True(t, found)
}

func TestSourceExclusionUnreferencedProviderSidecar(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentQoder, parser.AgentIcodemate} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			project := filepath.Join(root, "project")
			sidecar := filepath.Join(project, "session-a", "tool-results", "scratch.txt")
			require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
			require.NoError(t, os.WriteFile(sidecar, []byte("unused"), 0o600))
			content := testjsonl.NewSessionBuilder().AddClaudeUser("2024-01-01T00:00:00Z", "hello").AddClaudeAssistant("2024-01-01T00:00:01Z", "done").String()
			require.NoError(t, os.WriteFile(filepath.Join(project, "session-a.jsonl"), []byte(content), 0o600))
			database := openTestDB(t)
			engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"scratch.txt"}})
			t.Cleanup(engine.Close)
			engine.SyncAll(t.Context(), nil)
			session, err := database.GetSession(t.Context(), string(agent)+":session-a")
			require.NoError(t, err)
			require.NotNil(t, session)
		})
	}
}

func TestSourceExclusionCodeBuddyUnreferencedSidecar(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, "projects", "project")
	sidecar := filepath.Join(project, "run-a", "tool-results", "scratch.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
	require.NoError(t, os.WriteFile(sidecar, []byte("unused"), 0o600))
	transcript := `{"id":"u1","type":"message","role":"user","timestamp":1793000000001,"sessionId":"run-a","content":"Hello"}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(project, "run-a.jsonl"), []byte(transcript), 0o600))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodeBuddy: {home}}, Machine: "local", ExcludeSourcePatterns: []string{"scratch.txt"}})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	session, err := database.GetSession(t.Context(), "codebuddy:run-a")
	require.NoError(t, err)
	require.NotNil(t, session)
}

func TestSourceExcludedClaudeSymlinkSidecar(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "directory"}[directory], func(t *testing.T) {
			root := t.TempDir()
			project := filepath.Join(root, "project")
			sidecarDir := filepath.Join(project, "session-a", "tool-results")
			require.NoError(t, os.MkdirAll(filepath.Dir(sidecarDir), 0o755))
			targetDir := t.TempDir()
			target := filepath.Join(targetDir, "secret.txt")
			require.NoError(t, os.WriteFile(target, []byte("private tool result"), 0o600))
			if directory {
				if err := os.Symlink(targetDir, sidecarDir); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			} else {
				require.NoError(t, os.MkdirAll(sidecarDir, 0o755))
				if err := os.Symlink(target, filepath.Join(sidecarDir, "secret.txt")); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			sidecar := filepath.Join(sidecarDir, "secret.txt")
			resultPath, err := json.Marshal(sidecar)
			require.NoError(t, err)
			content, err := json.Marshal("<persisted-output>\nFull output saved to: " + sidecar + "\n</persisted-output>")
			require.NoError(t, err)
			transcript := `{"type":"user","sessionId":"session-a","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"hello"}}` + "\n" +
				`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"cat"}}]}}` + "\n" +
				`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + string(content) + `}]},"toolUseResult":{"persistedOutputPath":` + string(resultPath) + `}}` + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(project, "session-a.jsonl"), []byte(transcript), 0o600))
			database := openTestDB(t)
			config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"secret.txt"}}
			engine := NewEngine(t.Context(), database, config)
			t.Cleanup(engine.Close)
			engine.SyncAll(t.Context(), nil)
			session, err := database.GetSession(t.Context(), "session-a")
			require.NoError(t, err)
			assert.Nil(t, session)
			config.ExcludeSourcePatterns = nil
			allowed := NewEngine(t.Context(), database, config)
			t.Cleanup(allowed.Close)
			allowed.SyncAll(t.Context(), nil)
			messages, err := database.GetAllMessages(t.Context(), "session-a")
			require.NoError(t, err)
			require.Len(t, messages, 2)
			require.Len(t, messages[1].ToolCalls, 1)
			assert.Contains(t, messages[1].ToolCalls[0].ResultContent, "private tool result")
		})
	}
}

func TestSourceExcludedClaudeLayoutSidecar(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentIcodemate} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			project := filepath.Join(root, "project")
			sidecar := filepath.Join(project, "session-a", "tool-results", "secret.txt")
			require.NoError(t, os.MkdirAll(filepath.Dir(sidecar), 0o755))
			require.NoError(t, os.WriteFile(sidecar, []byte("private secret"), 0o600))
			path := filepath.Join(project, "session-a.jsonl")
			resultPath, err := json.Marshal(sidecar)
			require.NoError(t, err)
			content, err := json.Marshal("<persisted-output>\nOutput too large. Full output saved to: " + sidecar + "\n\nPreview:\npreview only\n</persisted-output>")
			require.NoError(t, err)
			transcript := `{"type":"user","sessionId":"session-a","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"hello"}}` + "\n" +
				`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"cat"}}]}}` + "\n" +
				`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + string(content) + `}]},"toolUseResult":{"persistedOutputPath":` + string(resultPath) + `}}` + "\n"
			require.NoError(t, os.WriteFile(path, []byte(transcript), 0o600))
			database := openTestDB(t)
			config := EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"secret.txt"}}
			engine := NewEngine(t.Context(), database, config)
			t.Cleanup(engine.Close)
			engine.SyncAll(t.Context(), nil)
			id := string(agent) + ":session-a"
			if agent == parser.AgentClaude {
				id = "session-a"
			}
			session, err := database.GetSession(t.Context(), id)
			require.NoError(t, err)
			assert.Nil(t, session)
			config.ExcludeSourcePatterns = nil
			again := NewEngine(t.Context(), database, config)
			t.Cleanup(again.Close)
			again.SyncAll(t.Context(), nil)
			session, err = database.GetSession(t.Context(), id)
			require.NoError(t, err)
			assert.NotNil(t, session)
			messages, err := database.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, messages, 2)
			require.Len(t, messages[1].ToolCalls, 1)
			assert.Contains(t, messages[1].ToolCalls[0].ResultContent, "private secret")
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			require.NoError(t, err)
			_, err = file.WriteString(`{"type":"user","sessionId":"session-a","uuid":"u3","parentUuid":"u2","message":{"content":"later"}}` + "\n")
			require.NoError(t, err)
			require.NoError(t, file.Close())
			config.ExcludeSourcePatterns = []string{"secret.txt"}
			excluded := NewEngine(t.Context(), database, config)
			t.Cleanup(excluded.Close)
			excluded.SyncAll(t.Context(), nil)
			pathExcluded, err := excluded.CheckPathSourceExcluded(t.Context(), path)
			require.NoError(t, err)
			assert.True(t, pathExcluded)
			require.ErrorIs(t, excluded.SyncSingleSessionContext(t.Context(), id), ErrSourceExcluded)
			stats := excluded.ResyncAll(t.Context(), nil)
			require.False(t, stats.Aborted, "%v", stats.Warnings)
			messages, err = database.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			assert.Len(t, messages, 2)
			require.Len(t, messages[1].ToolCalls, 1)
			assert.Contains(t, messages[1].ToolCalls[0].ResultContent, "private secret")
		})
	}
}

func TestSourceExcludedGrokCompanion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "project", grokRetryID)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "summary.json"), []byte(grokRetrySummary), 0o600))
	history := filepath.Join(dir, "chat_history.jsonl")
	require.NoError(t, os.WriteFile(history, []byte("{\"type\":\"user\",\"content\":\"hello\"}\n"), 0o600))
	database := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local"}
	engine := NewEngine(t.Context(), database, config)
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	messages, err := database.GetAllMessages(t.Context(), "grok:"+grokRetryID)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.NoError(t, os.WriteFile(history, []byte("{\"type\":\"user\",\"content\":\"hello\"}\n{\"type\":\"assistant\",\"content\":\"reply\"}\n"), 0o600))
	config.ExcludeSourcePatterns = []string{"chat_history.jsonl"}
	excluded := NewEngine(t.Context(), database, config)
	t.Cleanup(excluded.Close)
	excluded.SyncAll(t.Context(), nil)
	require.ErrorIs(t, excluded.SyncSingleSessionContext(t.Context(), "grok:"+grokRetryID), ErrSourceExcluded)
	require.NoError(t, excluded.SyncPathsContext(t.Context(), []string{history}))
	messages, err = database.GetAllMessages(t.Context(), "grok:"+grokRetryID)
	require.NoError(t, err)
	assert.Len(t, messages, 1)
	stats := excluded.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "%v", stats.Warnings)
	messages, err = database.GetAllMessages(t.Context(), "grok:"+grokRetryID)
	require.NoError(t, err)
	assert.Len(t, messages, 1)
	again := NewEngine(t.Context(), database, EngineConfig{AgentDirs: config.AgentDirs, Machine: "local"})
	t.Cleanup(again.Close)
	again.SyncAll(t.Context(), nil)
	messages, err = database.GetAllMessages(t.Context(), "grok:"+grokRetryID)
	require.NoError(t, err)
	assert.Len(t, messages, 2)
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

func TestSourceExcludedCrushFileRootRefresh(t *testing.T) {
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

func TestSourceExcludedFxArtifact(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "session-a")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "tool-results"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "session.json"), []byte(`{"schema_version":4}`), 0o600))
	events := `{"schema_version":3,"timestamp_ms":1000,"event":{"user":{"text":"hello"}}}
{"schema_version":3,"timestamp_ms":2000,"event":{"tool_result":{"call_id":"one","preview":"Full","artifact_ref":"result.txt","stored_bytes":16}}}`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(events), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tool-results", "result.txt"), []byte("Full tool output"), 0o600))
	database := openTestDB(t)
	config := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"result.txt"}}
	engine := NewEngine(t.Context(), database, config)
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	session, err := database.GetSession(t.Context(), "fx:session-a")
	require.NoError(t, err)
	assert.Nil(t, session)
	config.ExcludeSourcePatterns = nil
	again := NewEngine(t.Context(), database, config)
	t.Cleanup(again.Close)
	again.SyncAll(t.Context(), nil)
	session, err = database.GetSession(t.Context(), "fx:session-a")
	require.NoError(t, err)
	assert.NotNil(t, session)
}
