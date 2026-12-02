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
	var phases []Phase
	stats := engine.SyncAll(ctx, func(progress Progress) {
		phases = append(phases, progress.Phase)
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
	require.NotEmpty(t, phases)
	require.Equal(t, PhasePreparingResync, phases[0])
	require.True(t, observed)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
}

func TestScopedUpgradeRemovalErrorAbortsSync(t *testing.T) {
	ctx := t.Context()
	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		for _, stmt := range []string{
			`INSERT OR REPLACE INTO stats (key, value) VALUES ('scoped_upgrade_pending', 198)`,
			`DELETE FROM stats WHERE key='tool_substring_index_ready'`,
			`DROP TABLE IF EXISTS tool_input_trigram_fts`,
			`CREATE VIEW tool_input_trigram_fts AS SELECT 1 AS x`,
		} {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}))
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	defer engine.Close()
	stats := engine.SyncAll(ctx, nil)
	require.True(t, stats.Aborted)
	require.NotEmpty(t, stats.Warnings)
	require.Contains(t, stats.Warnings[0], "removing retired tool search index")
	require.Contains(t, stats.abortCause, "removing retired tool search index")
}

func TestOrdinarySyncStartsWithDiscovery(t *testing.T) {
	ctx := t.Context()
	database, err := db.OpenIsolated(ctx, filepath.Join(t.TempDir(), "archive.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = database.Close() })
	engine := NewEngine(ctx, database, EngineConfig{Machine: "local"})
	defer engine.Close()
	var phases []Phase
	stats := engine.SyncAll(ctx, func(progress Progress) { phases = append(phases, progress.Phase) })
	require.False(t, stats.Aborted)
	require.NotEmpty(t, phases)
	require.Equal(t, PhaseDiscovering, phases[0])
}
