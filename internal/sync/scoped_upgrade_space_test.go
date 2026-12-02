package sync

import (
	"database/sql"
	"fmt"
	"math/rand"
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

	rng := rand.New(rand.NewSource(1))
	randomText := func(n int) string {
		text := make([]byte, n)
		for i := range text {
			text[i] = "abcdefghijklmnopqrstuvwxyz"[rng.Intn(26)]
		}
		return string(text)
	}
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		for i := range 500 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index) VALUES('old',0,'','stdout','success',?,500,?)`, randomText(500), i); err != nil {
				return err
			}
		}
		return nil
	}))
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
	var tables int
	require.NoError(t, database.Reader().QueryRow(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('tool_input_trigram_fts','tool_result_trigram_fts','tool_event_trigram_fts')`).Scan(&tables))
	require.Equal(t, 3, tables)
	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		var pages int
		if err := tx.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", pages))
		return err
	}))
	writeSession("new", randomText(12000))
	engine = NewEngine(ctx, database, cfg)
	defer engine.Close()
	var preparing, observed bool
	stats := engine.SyncAll(ctx, func(progress Progress) {
		if progress.Phase == PhasePreparingResync {
			preparing = true
			var tables int
			require.NoError(t, database.Reader().QueryRow(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('tool_input_trigram_fts','tool_result_trigram_fts','tool_event_trigram_fts')`).Scan(&tables))
			require.Equal(t, 3, tables)
		}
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
	require.True(t, preparing)
	require.True(t, observed)
	require.Zero(t, stats.Failed)
	require.Equal(t, 2, stats.Synced)
}
