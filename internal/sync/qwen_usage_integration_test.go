package sync_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func TestQwenUsageAcrossMidnight(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "project", "chats")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "turn.jsonl")
	const first = `{"uuid":"u1","sessionId":"turn","timestamp":"2026-12-15T23:59:50Z","type":"user","message":{"role":"user","parts":[{"text":"Read a.go"}]}}
{"uuid":"u2","sessionId":"turn","timestamp":"2026-12-15T23:59:52Z","type":"assistant","model":"openrouter/qwen/qwen3.7-flash","message":{"role":"model","parts":[{"functionCall":{"id":"c1","name":"read_file","args":{"path":"a.go"}}}]},"usageMetadata":{"promptTokenCount":19000,"candidatesTokenCount":200}}
`
	const rest = `{"uuid":"u3","sessionId":"turn","timestamp":"2026-12-16T00:00:01Z","type":"user","message":{"role":"user","parts":[{"functionResponse":{"id":"c1","name":"read_file","response":{"output":"package main"}}}]}}
{"uuid":"u4","sessionId":"turn","timestamp":"2026-12-16T00:00:04Z","type":"assistant","model":"openrouter/qwen/qwen3.7-flash","message":{"role":"model","parts":[{"text":"Done."}]},"usageMetadata":{"promptTokenCount":21000,"cachedContentTokenCount":16000,"candidatesTokenCount":400}}
`
	d := dbtest.OpenTestDB(t)
	d.SetEmptyCatalogPricing(db.FallbackRateMap())
	engine := sync.NewEngine(ctx, d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentQwen: {root}}, Machine: "local"})
	for _, data := range []string{first, first + rest} {
		require.NoError(t, os.WriteFile(path, []byte(data), 0o644))
		require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	}
	sess, err := d.GetSession(ctx, "qwen:turn")
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Equal(t, 2, sess.MessageCount)
	assert.Equal(t, 21000, sess.PeakContextTokens)
	usage, err := d.GetSessionUsage(ctx, sess.ID, true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.EqualValues(t, 894, usage.Cost.Microdollars)
	assert.EqualValues(t, 600, usage.TotalOutputTokens)
	for day, cost := range map[string]int{"2026-12-15": 596, "2026-12-16": 298} {
		daily, err := d.GetDailyUsage(ctx, db.UsageFilter{From: day, To: day, Timezone: "UTC"})
		require.NoError(t, err)
		assert.EqualValues(t, cost, daily.Totals.TotalCost.Microdollars, day)
	}
}
