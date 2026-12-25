package sync_test

import (
	"os"
	"path/filepath"
	"strings"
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
	require.NoError(t, os.WriteFile(path, []byte(first+rest), 0o644))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	assertCosts := func() {
		for day, cost := range map[string]int{"2026-12-15": 596, "2026-12-16": 298} {
			daily, err := d.GetDailyUsage(ctx, db.UsageFilter{From: day, To: day, Timezone: "UTC"})
			require.NoError(t, err)
			assert.EqualValues(t, cost, daily.Totals.TotalCost.Microdollars, day)
		}
	}
	assertCosts()

	// A shortened transcript keeps the archived reply, so it must keep
	// the bill for every request in that reply.
	// The second cut leaves no request with usage.
	prompt, _, _ := strings.Cut(first, "\n")
	for _, shortened := range []string{first, prompt + "\n"} {
		require.NoError(t, os.WriteFile(path, []byte(shortened), 0o644))
		require.NoError(t, engine.SyncPathsContext(ctx, []string{path}))
		messages, err := d.GetAllMessages(ctx, "qwen:turn")
		require.NoError(t, err)
		require.Len(t, messages, 2)
		assert.Equal(t, "Done.", messages[1].Content)
		assertCosts()
	}
}
