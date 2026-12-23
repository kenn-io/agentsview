package sync_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

const clineCostID = "cline:cost"

func clineCostFixture(t *testing.T, model string, metrics bool, cost *float64) sync.EngineConfig {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "data", "sessions", "cost")
	tokens := map[string]int{"inputTokens": 1000, "outputTokens": 3500}
	meta := map[string]any{"usage": tokens}
	if cost != nil {
		meta["totalCost"] = *cost
	}
	writeJSONFile(t, filepath.Join(dir, "cost.json"), map[string]any{
		"session_id": "cost", "cwd": "/workspace/project", "model": model, "metadata": meta,
	})
	reply := map[string]any{
		"id": "2", "role": "assistant", "ts": 1789034402000,
		"content": []map[string]string{{"type": "text", "text": "world"}},
	}
	if metrics {
		reply["metrics"] = tokens
	}
	writeJSONFile(t, filepath.Join(dir, "cost.messages.json"), map[string]any{
		"messages": []map[string]any{
			{"id": "1", "role": "user", "ts": 1789034400000,
				"content": []map[string]string{{"type": "text", "text": "hello"}}},
			reply,
		},
	})
	return sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCline: {root}}, Machine: "local"}
}

func syncClineCost(t *testing.T, path string, cfg sync.EngineConfig) *db.DB {
	t.Helper()
	database, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	require.False(t, database.NeedsResync())
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: usageOnlyModel, OutputPerMTok: money.MustParseDollars("10"),
	}}))
	engine := sync.NewEngine(t.Context(), database, cfg)
	defer engine.Close()
	stats := engine.SyncAll(t.Context(), nil)
	require.Zero(t, stats.Failed)
	require.Equal(t, 1, stats.Synced)
	return database
}

func TestClineSessionCost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, model string
		metrics     bool
		cost        *float64
		want        string
	}{
		{"estimate", usageOnlyModel, true, nil, "0.035"},
		{"aggregate", usageOnlyModel, false, new(0.08), "0.08"},
		{"reported", usageOnlyModel, true, new(0.08), "0.08"},
		{"free", usageOnlyModel, true, new(0.0), "0"},
		{"unpriced", "unknown-cline-model", true, new(0.08), "0.08"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := clineCostFixture(t, tc.model, tc.metrics, tc.cost)
			database := syncClineCost(t, filepath.Join(t.TempDir(), "archive.db"), cfg)
			defer func() { require.NoError(t, database.Close()) }()
			want := money.MustParseDollars(tc.want)
			session, err := database.GetSessionUsage(t.Context(), clineCostID, true)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.True(t, session.HasCost)
			assert.Equal(t, want, session.Cost)
			daily, err := database.GetDailyUsage(t.Context(), db.UsageFilter{From: "2026-09-10", To: "2026-09-10", Timezone: "UTC"})
			require.NoError(t, err)
			assert.Equal(t, want, daily.Totals.TotalCost)
			assert.Equal(t, 1000, daily.Totals.InputTokens)
			assert.Equal(t, 3500, daily.Totals.OutputTokens)
		})
	}
}

func TestClineSessionCostUpgrade(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cfg := clineCostFixture(t, usageOnlyModel, true, new(0.08))
	path := filepath.Join(t.TempDir(), "archive.db")
	database := syncClineCost(t, path, cfg)
	before := fetchMessages(t, database, clineCostID)
	require.Len(t, before, 2)
	_, err := database.PinMessage(ctx, clineCostID, before[1].ID, new("saved reply"))
	require.NoError(t, err)
	require.NoError(t, database.Close())

	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `
		UPDATE usage_events SET cost_source = '' WHERE session_id = ?;
		UPDATE sessions SET data_version = 246 WHERE id = ?;
		PRAGMA user_version = 246`, clineCostID, clineCostID)
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	upgraded := syncClineCost(t, path, cfg)
	defer func() { require.NoError(t, upgraded.Close()) }()
	session, err := upgraded.GetSessionUsage(ctx, clineCostID, true)
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, money.MustParseDollars("0.08"), session.Cost)
	after := fetchMessages(t, upgraded, clineCostID)
	require.Len(t, after, 2)
	assert.Equal(t, before[1].ID, after[1].ID)
	pins, err := upgraded.ListPinnedMessages(ctx, clineCostID, "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, after[1].ID, pins[0].MessageID)
}
