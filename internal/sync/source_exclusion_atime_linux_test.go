//go:build linux

package sync_test

import (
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
	"golang.org/x/sys/unix"
)

func TestExcludedCodexIndexOutsideRootIsNotRead(t *testing.T) {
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
	info, err := os.Stat(index)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(index, time.Unix(1, 0), info.ModTime()))
	var before, after unix.Stat_t
	require.NoError(t, unix.Stat(index, &before))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", ExcludeSourcePatterns: []string{parser.CodexSessionIndexFilename}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{index}))
	require.NoError(t, unix.Stat(index, &after))
	assert.Equal(t, before.Atim, after.Atim)
}

func TestExcludedCodexParentIsNotReadByFork(t *testing.T) {
	root := filepath.Join(t.TempDir(), "sessions")
	require.NoError(t, os.MkdirAll(root, 0o755))
	parentID := "019fc451-42d5-7dc1-9186-e6e41a43461d"
	childID := "019ff37b-7bda-76c0-9120-81a7ffc8cf19"
	parent := filepath.Join(root, "rollout-2024-01-01T09-00-00-"+parentID+".jsonl")
	child := filepath.Join(root, "rollout-2024-01-01T10-00-00-"+childID+".jsonl")
	require.NoError(t, os.WriteFile(parent, []byte(testjsonl.CodexSessionMetaJSON(parentID, "/workspace", "user", tsEarly)+"\n"), 0o600))
	require.NoError(t, os.WriteFile(child, []byte(testjsonl.CodexForkedSessionMetaJSON(childID, parentID, "/workspace", "user", tsEarly)+"\n"), 0o600))
	info, err := os.Stat(parent)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(parent, time.Unix(1, 0), info.ModTime()))
	var before, after unix.Stat_t
	require.NoError(t, unix.Stat(parent, &before))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", ExcludeSourcePatterns: []string{filepath.Base(parent)}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assert.Equal(t, 2, stats.Skipped)
	require.NoError(t, unix.Stat(parent, &after))
	assert.Equal(t, before.Atim, after.Atim)
}

func TestExcludedCrushRegistryIsNotRead(t *testing.T) {
	root := t.TempDir()
	registry := filepath.Join(root, "projects.json")
	require.NoError(t, os.WriteFile(registry, []byte(`{"projects":[]}`), 0o644))
	info, err := os.Stat(registry)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(registry, time.Unix(1, 0), info.ModTime()))
	var before, after unix.Stat_t
	require.NoError(t, unix.Stat(registry, &before))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCrush: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"projects.json"}})
	t.Cleanup(engine.Close)
	engine.SyncAll(t.Context(), nil)
	require.NoError(t, unix.Stat(registry, &after))
	assert.Equal(t, before.Atim, after.Atim)
}

func TestExcludedClaudePrimaryAndLineageSiblingAreNotRead(t *testing.T) {
	for _, excludedName := range []string{"fork.jsonl", "parent.jsonl"} {
		t.Run(excludedName, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "project")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			parent := `{"type":"user","uuid":"u1","timestamp":"2026-01-01T10:00:00Z","sessionId":"parent","message":{"content":"hello"}}` + "\n"
			fork := `{"type":"user","uuid":"u1","timestamp":"2026-01-01T10:00:00Z","sessionId":"fork","sessionKind":"bg","message":{"content":"hello"}}` + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "parent.jsonl"), []byte(parent), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fork.jsonl"), []byte(fork), 0o600))
			path := filepath.Join(dir, excludedName)
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.NoError(t, os.Chtimes(path, time.Unix(1, 0), info.ModTime()))
			var before, after unix.Stat_t
			require.NoError(t, unix.Stat(path, &before))
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ExcludeSourcePatterns: []string{excludedName}})
			t.Cleanup(engine.Close)
			stats := engine.SyncAll(t.Context(), nil)
			assert.Zero(t, stats.Failed)
			require.NoError(t, unix.Stat(path, &after))
			assert.Equal(t, before.Atim, after.Atim)
		})
	}
}

func TestClaudePollingNoticesNewExcludedLineageSibling(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	fork := `{"type":"user","uuid":"u1","timestamp":"2026-01-01T10:00:00Z","sessionId":"fork","sessionKind":"bg","message":{"content":"hello"}}` + "\n"
	parent := `{"type":"user","uuid":"u1","timestamp":"2026-01-01T10:00:00Z","sessionId":"parent","message":{"content":"hello"}}` + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fork.jsonl"), []byte(fork), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"parent.jsonl"}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)
	engine.SyncAll(t.Context(), nil)
	require.NotZero(t, engine.SourceMtime(t.Context(), "fork"))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "parent.jsonl"), []byte(parent), 0o600))
	assert.Zero(t, engine.SourceMtime(t.Context(), "fork"))
}

func TestFxUnrelatedPatternDoesNotScanTranscript(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "session-a")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "tool-results"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "session.json"), []byte(`{"schema_version":4}`), 0o600))
	path := filepath.Join(dir, "events.jsonl")
	content := `{"schema_version":3,"timestamp_ms":1000,"event":{"user":{"text":"hello"}}}` + "\n" + `{"schema_version":3,"timestamp_ms":2000,"event":{"tool_result":{"call_id":"one","preview":"Full","artifact_ref":"result.txt","stored_bytes":16}}}` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "tool-results", "result.txt"), []byte("Full tool output"), 0o600))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentFx: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"unrelated"}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	require.Equal(t, 1, stats.Synced)
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(path, time.Unix(1, 0), info.ModTime()))
	var before, after unix.Stat_t
	require.NoError(t, unix.Stat(path, &before))
	provider, ok := parser.NewProvider(parser.AgentFx, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	require.NotNil(t, sources[0].ContentExcluded)
	excluded, err := sources[0].ContentExcluded(t.Context(), func(candidate string) bool { return filepath.Base(candidate) == "unrelated" })
	require.NoError(t, err)
	assert.False(t, excluded)
	require.NoError(t, unix.Stat(path, &after))
	assert.Equal(t, before.Atim, after.Atim)
}

func TestExcludedEvenerMetadataIsNotRead(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for _, id := range []string{"skip", "keep"} {
		transcript := `{"kind":"header","format_version":2,"session_id":"` + id + `","created_at":"2026-01-01T00:00:00Z"}` + "\n" + `{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","timestamp":"2026-01-01T00:01:00Z","message":{"role":"user","content":[{"kind":"text","text":"hello"}]}}}` + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, id+".transcript.jsonl"), []byte(transcript), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, id+".meta.json"), []byte(`{"id":"`+id+`"}`), 0o600))
	}
	metadata := filepath.Join(dir, "skip.meta.json")
	info, err := os.Stat(metadata)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(metadata, time.Unix(1, 0), info.ModTime()))
	var before, after unix.Stat_t
	require.NoError(t, unix.Stat(metadata, &before))
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentEvener: {root}}, Machine: "local", ExcludeSourcePatterns: []string{"skip.meta.json"}})
	t.Cleanup(engine.Close)
	stats := engine.SyncAll(t.Context(), nil)
	assert.Zero(t, stats.Failed)
	assertSessionMessageCount(t, database, "evener:keep", 1)
	session, err := database.GetSession(t.Context(), "evener:skip")
	require.NoError(t, err)
	assert.Nil(t, session)
	require.NoError(t, unix.Stat(metadata, &after))
	assert.Equal(t, before.Atim, after.Atim)
}

func TestExcludedOpenCodePollingDoesNotReadDatabase(t *testing.T) {
	root := t.TempDir()
	oc := createOpenCodeDB(t, root)
	oc.addProject(t, "project-a", "/project")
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
	info, err := os.Stat(oc.path)
	require.NoError(t, err)
	require.NoError(t, os.Chtimes(oc.path, time.Unix(1, 0), info.ModTime()))
	var before, after unix.Stat_t
	require.NoError(t, unix.Stat(oc.path, &before))
	assert.Zero(t, excluded.SourceMtime(t.Context(), "opencode:session-a"))
	provider, ok := parser.NewProvider(parser.AgentOpenCode, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	ctx := parser.WithSourcePathExcluded(t.Context(), func(_ parser.AgentType, _, candidate string) bool { return candidate == oc.path })
	_, found, err := provider.FindSource(ctx, parser.FindSourceRequest{RawSessionID: "session-a"})
	require.NoError(t, err)
	assert.False(t, found)
	require.NoError(t, unix.Stat(oc.path, &after))
	assert.Equal(t, before.Atim, after.Atim)
	assertSessionMessageCount(t, database, "opencode:session-a", 1)
	_, err = oc.db.ExecContext(t.Context(), `PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0; UPDATE session SET title='updated' WHERE id='session-a'`)
	require.NoError(t, err)
	wal := oc.path + "-wal"
	walInfo, err := os.Stat(wal)
	require.NoError(t, err)
	require.Greater(t, walInfo.Size(), int64(32))
	config.ExcludeSourcePatterns = []string{"opencode.db-wal"}
	excludedWAL := sync.NewEngine(t.Context(), database, config)
	t.Cleanup(excludedWAL.Close)
	require.NoError(t, os.Chtimes(oc.path, time.Unix(1, 0), info.ModTime()))
	require.NoError(t, unix.Stat(oc.path, &before))
	assert.Zero(t, excludedWAL.SourceMtime(t.Context(), "opencode:session-a"))
	require.NoError(t, unix.Stat(oc.path, &after))
	assert.Equal(t, before.Atim, after.Atim)
	assertSessionMessageCount(t, database, "opencode:session-a", 1)
}

func TestExcludedAntigravityTitleStoreIsNotRead(t *testing.T) {
	for _, suffix := range []string{"", "-wal"} {
		t.Run("store"+suffix, func(t *testing.T) {
			root := t.TempDir()
			store := dbtest.SetAntigravityTitle(t, root, "First")
			if suffix != "" {
				require.NoError(t, os.WriteFile(store+suffix, []byte("test"), 0o600))
			}
			database := dbtest.OpenTestDB(t)
			engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentAntigravity: {root}}, ExcludeSourcePatterns: []string{parser.AntigravitySummariesDBName + suffix}})
			t.Cleanup(engine.Close)
			info, err := os.Stat(store)
			require.NoError(t, err)
			require.NoError(t, os.Chtimes(store, time.Unix(1, 0), info.ModTime()))
			var before, after unix.Stat_t
			require.NoError(t, unix.Stat(store, &before))
			engine.SyncAll(t.Context(), nil)
			require.NoError(t, engine.SyncPathsContext(t.Context(), []string{store + "-wal"}))
			require.NoError(t, unix.Stat(store, &after))
			assert.Equal(t, before.Atim, after.Atim)
		})
	}
}
