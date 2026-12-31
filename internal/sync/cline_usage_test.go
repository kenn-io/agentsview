package sync_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

const (
	clineCostID    = "cline:cost"
	clineCostModel = "cline-test-model"
)

func clineCostFixture(t *testing.T) sync.EngineConfig {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "data", "sessions", "cost")
	tokens := map[string]int{"inputTokens": 1000, "outputTokens": 3500}
	meta := map[string]any{"usage": tokens, "totalCost": 0.08}
	writeJSONFile(t, filepath.Join(dir, "cost.json"), map[string]any{
		"session_id": "cost", "cwd": "/workspace/project", "model": clineCostModel, "metadata": meta,
	})
	reply := map[string]any{
		"id": "2", "role": "assistant", "ts": 1789034402000,
		"content": []map[string]string{{"type": "text", "text": "world"}},
		"metrics": tokens,
	}
	writeJSONFile(t, filepath.Join(dir, "cost.messages.json"), map[string]any{
		"messages": []map[string]any{
			{
				"id": "1", "role": "user", "ts": 1789034400000,
				"content": []map[string]string{{"type": "text", "text": "hello"}},
			},
			reply,
		},
	})
	return sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCline: {root}}, Machine: "local"}
}

func syncClineCost(t *testing.T, path string, cfg sync.EngineConfig) *archivedb.DB {
	t.Helper()
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
	require.NoError(t, err)
	require.False(t, database.NeedsResync())
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:  clineCostModel,
		InputPerMTok:  money.MustParseDollars("1"),
		OutputPerMTok: money.MustParseDollars("10"),
	}}))
	engine := sync.NewEngine(t.Context(), database, cfg)
	defer engine.Close()
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	return database
}

func TestClineSessionCostUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := clineCostFixture(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	database := syncClineCost(t, path, cfg)
	require.NoError(t, database.Close())

	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `
		UPDATE usage_events SET cost_source = '' WHERE session_id = ?;
		UPDATE sessions SET data_version = 259 WHERE id = ?;
		PRAGMA user_version = 259`, clineCostID, clineCostID)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	upgraded := syncClineCost(t, path, cfg)
	defer func() { require.NoError(t, upgraded.Close()) }()
	session, err := upgraded.GetSessionUsage(ctx, clineCostID, true)
	require.NoError(t, err)
	require.NotNil(t, session)
	want := money.MustParseDollars("0.08")
	assert.True(t, session.HasCost)
	assert.Equal(t, want, session.Cost)
	daily, err := upgraded.GetDailyUsage(ctx, usagedb.UsageFilter{From: "2026-09-10", To: "2026-09-10", Timezone: "UTC"})
	require.NoError(t, err)
	assert.Equal(t, want, daily.Totals.TotalCost)
	assert.Equal(t, 1000, daily.Totals.InputTokens)
	assert.Equal(t, 3500, daily.Totals.OutputTokens)
}
