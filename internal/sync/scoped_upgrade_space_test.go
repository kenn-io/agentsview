package sync

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestScopedUpgradeReclaimsToolIndexBeforeSync(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project-a")
	require.NoError(t, os.MkdirAll(project, 0o700))
	writeSession := func(id, text string) {
		content := testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-01-02T00:00:00Z", text, id).AddClaudeAssistant("2026-01-02T00:00:01Z", text).String()
		require.NoError(t, os.WriteFile(filepath.Join(project, id+".jsonl"), []byte(content), 0o600))
	}
	writeSession("old", "old session")
	path := filepath.Join(t.TempDir(), "archive.db")
	database, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}, Machine: "local"}
	engine := NewEngine(ctx, database, cfg)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)
	engine.Close()

	require.NoError(t, database.Close())
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `UPDATE sessions SET data_version=197`)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `PRAGMA user_version=197`)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	database, err = db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	pending, err := database.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	require.True(t, pending)
	engine = NewEngine(ctx, database, cfg)
	defer engine.Close()
	var observed bool
	stats := engine.SyncAll(ctx, func(progress Progress) {
		if progress.Phase == PhaseDiscovering && !observed {
			observed = true
			pending, err := database.ScopedUpgradePending(ctx)
			require.NoError(t, err)
			require.True(t, pending)
			var tables int
			require.NoError(t, database.Reader().QueryRow(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('tool_input_trigram_fts','tool_result_trigram_fts','tool_event_trigram_fts')`).Scan(&tables))
			require.Zero(t, tables)
		}
	})
	require.True(t, observed)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
}
