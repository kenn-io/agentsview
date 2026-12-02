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
	"golang.org/x/sys/unix"
)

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
