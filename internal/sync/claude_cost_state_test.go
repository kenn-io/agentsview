package sync_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/sync/syncenv"
)

// Claude Code records the running cost of a session many times. Each record
// replaces the stored total and must not make sync read the transcript again.
func TestClaudeAppendedCostStateUpdatesTotalWithoutFullParse(t *testing.T) {
	t.Parallel()
	costState := func(usd string) string {
		return `{"type":"cost-state","sessionId":"cost","totalCostUSD":` + usd + `,"modelUsage":{"model-a":` +
			`{"inputTokens":10,"outputTokens":20,"costUSD":` + usd + `}},"hasUnknownModelCost":false}`
	}
	counter := &claudeFullParseCounter{inner: claudeSplitFactory(t)}
	env, dir := newClaudeSplitTestEnv(t, counter, config.ArchiveContentFull)
	path := filepath.Join(dir, "proj", "cost.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(
		[]string{claudeHookResumeUser, claudeHookResumeAnswer, costState("0.25")}, "\n",
	)+"\n"), 0o600))
	env.Engine.SyncAll(t.Context(), nil)
	counter.full.Store(0)

	for _, step := range []struct {
		name     string
		lines    []string
		want     int64
		messages int
	}{
		{"record alone", []string{costState("0.5")}, 500_000, 2},
		{"record with a new prompt", []string{claudeHookResumeNextUser, costState("0.75")}, 750_000, 3},
		{"prompt without a record", []string{
			`{"type":"user","uuid":"u3","parentUuid":"u2","timestamp":"2024-01-01T00:00:05Z","message":{"role":"user","content":"last request"}}`,
		}, 750_000, 4},
	} {
		appendClaudeSplitLines(t, path, step.lines...)
		env.Engine.SyncPaths([]string{path})
		total, err := env.DB.GetSessionUsageTotal(t.Context(), "cost")
		require.NoError(t, err)
		require.NotNil(t, total, step.name)
		assert.Equal(t, claude.ClaudeCostStateSource, total.Source, step.name)
		assert.Equal(t, &money.Money{Microdollars: step.want}, total.Cost, step.name)
		assert.Len(t, syncenv.FetchMessages(t, env.DB, "cost"), step.messages, step.name)
	}
	assert.Zero(t, counter.full.Load(), "appended cost records must not cause whole-source reads")
}
