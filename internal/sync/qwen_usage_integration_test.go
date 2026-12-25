package sync_test

import (
	"database/sql"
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

const qwenFirstRequest = `{"uuid":"u1","sessionId":"turn","timestamp":"2026-12-15T23:59:50Z","type":"user","message":{"role":"user","parts":[{"text":"Read a.go"}]}}
{"uuid":"u2","sessionId":"turn","timestamp":"2026-12-15T23:59:52Z","type":"assistant","model":"openrouter/qwen/qwen3.7-flash","message":{"role":"model","parts":[{"functionCall":{"id":"c1","name":"read_file","args":{"path":"a.go"}}}]},"usageMetadata":{"promptTokenCount":19000,"candidatesTokenCount":200}}
`

const qwenSecondRequest = `{"uuid":"u3","sessionId":"turn","timestamp":"2026-12-16T00:00:01Z","type":"user","message":{"role":"user","parts":[{"functionResponse":{"id":"c1","name":"read_file","response":{"output":"package main"}}}]}}
{"uuid":"u4","sessionId":"turn","timestamp":"2026-12-16T00:00:04Z","type":"assistant","model":"openrouter/qwen/qwen3.7-flash","message":{"role":"model","parts":[{"text":"Done."}]},"usageMetadata":{"promptTokenCount":21000,"cachedContentTokenCount":16000,"candidatesTokenCount":400}}
`

const qwenThirdRequest = `{"uuid":"u5","sessionId":"turn","timestamp":"2026-12-17T00:00:01Z","type":"user","message":{"role":"user","parts":[{"text":"Now b.go"}]}}
{"uuid":"u6","sessionId":"turn","timestamp":"2026-12-17T00:00:04Z","type":"assistant","model":"openrouter/qwen/qwen3.7-flash","message":{"role":"model","parts":[{"text":"Read it."}]},"usageMetadata":{"promptTokenCount":21000,"cachedContentTokenCount":16000,"candidatesTokenCount":400}}
`

// syncQwenTurn syncs transcript as the session "qwen:turn".
func syncQwenTurn(t *testing.T, transcript string) (*sync.Engine, *db.DB, string) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "project", "chats")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "turn.jsonl")
	d := dbtest.OpenTestDB(t)
	d.SetEmptyCatalogPricing(db.FallbackRateMap())
	engine := sync.NewEngine(ctx, d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentQwen: {root}}, Machine: "local"})
	require.NoError(t, os.WriteFile(path, []byte(transcript), 0o644))
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	return engine, d, path
}

func assertQwenDailyCosts(t *testing.T, d *db.DB, costs map[string]int) {
	t.Helper()
	for day, cost := range costs {
		daily, err := d.GetDailyUsage(t.Context(), db.UsageFilter{From: day, To: day, Timezone: "UTC"})
		require.NoError(t, err)
		assert.EqualValues(t, cost, daily.Totals.TotalCost.Microdollars, day)
	}
}

func rewriteQwenTurn(t *testing.T, engine *sync.Engine, path, transcript string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(transcript), 0o644))
	require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
}

func TestQwenUsageAcrossMidnight(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	engine, d, path := syncQwenTurn(t, qwenFirstRequest+qwenSecondRequest)
	costs := map[string]int{"2026-12-15": 596, "2026-12-16": 298}
	assertQwenDailyCosts(t, d, costs)

	// A shortened transcript keeps the archived reply, so it must keep
	// the bill for every request in that reply.
	// The second cut leaves no request with usage.
	prompt, _, _ := strings.Cut(qwenFirstRequest, "\n")
	for _, shortened := range []string{qwenFirstRequest, prompt + "\n"} {
		rewriteQwenTurn(t, engine, path, shortened)
		messages, err := d.GetAllMessages(ctx, "qwen:turn")
		require.NoError(t, err)
		require.Len(t, messages, 2)
		assert.Equal(t, "Done.", messages[1].Content)
		assertQwenDailyCosts(t, d, costs)
	}
}

func TestQwenUsageWhenShortenedTranscriptContinues(t *testing.T) {
	t.Parallel()
	engine, d, path := syncQwenTurn(t, qwenFirstRequest+qwenSecondRequest)
	rewriteQwenTurn(t, engine, path, qwenFirstRequest)
	costs := map[string]int{"2026-12-15": 596, "2026-12-16": 298, "2026-12-17": 298}

	// The last write restores the cut lines, whose requests are already billed.
	for _, transcript := range []string{
		qwenFirstRequest + qwenThirdRequest,
		qwenFirstRequest + qwenSecondRequest + qwenThirdRequest,
	} {
		rewriteQwenTurn(t, engine, path, transcript)
		assertQwenDailyCosts(t, d, costs)
	}
}

// The upgrade reparse replaces messages, so a shortened transcript must not
// take the archived reply and its bill with it.
func TestQwenUpgradeKeepsReplyCutFromTranscript(t *testing.T) {
	t.Parallel()
	prompt, _, _ := strings.Cut(qwenFirstRequest, "\n")
	// Cutting after the tool call leaves as many messages as the full turn.
	for name, shortened := range map[string]string{"after prompt": prompt + "\n", "after tool call": qwenFirstRequest} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			engine, d, path := syncQwenTurn(t, qwenFirstRequest+qwenSecondRequest)
			engine.Close()
			require.NoError(t, d.Close())
			archive, err := sql.Open("sqlite3", d.Path())
			require.NoError(t, err)
			_, err = archive.ExecContext(ctx, "UPDATE sessions SET data_version = 277; PRAGMA user_version = 277")
			require.NoError(t, err)
			require.NoError(t, archive.Close())
			require.NoError(t, os.WriteFile(path, []byte(shortened), 0o644))

			reopened, err := db.OpenIsolated(ctx, d.Path())
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
			reopened.SetEmptyCatalogPricing(db.FallbackRateMap())
			root := filepath.Dir(filepath.Dir(filepath.Dir(path)))
			upgraded := sync.NewEngine(ctx, reopened, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentQwen: {root}}, Machine: "local"})
			t.Cleanup(upgraded.Close)
			require.Zero(t, upgraded.SyncAll(ctx, nil).Failed)

			messages, err := reopened.GetAllMessages(ctx, "qwen:turn")
			require.NoError(t, err)
			require.Len(t, messages, 2)
			assert.Equal(t, "Done.", messages[1].Content)
			assertQwenDailyCosts(t, reopened, map[string]int{"2026-12-15": 596, "2026-12-16": 298})
		})
	}
}

// Records archived without a request identity are replaced by the reparse.
func TestQwenUsageReplacesRecordsWithoutRequestIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	engine, d, path := syncQwenTurn(t, qwenFirstRequest+qwenSecondRequest)
	events, err := d.GetUsageEvents(ctx, "qwen:turn")
	require.NoError(t, err)
	require.Len(t, events, 2)
	for i := range events {
		events[i].DedupKey = ""
	}
	require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "qwen:turn", events))

	rewriteQwenTurn(t, engine, path, qwenFirstRequest+qwenSecondRequest+qwenThirdRequest)
	assertQwenDailyCosts(t, d, map[string]int{"2026-12-15": 596, "2026-12-16": 298, "2026-12-17": 298})
}

// A child's model can come from its .meta.json alone, which can be deleted
// while the transcript stays.
func TestQwenChildUsageKeepsModelWithoutMetadata(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := t.TempDir()
	dir := filepath.Join(root, "project", "subagents", "turn")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	path := filepath.Join(dir, "agent-a1.jsonl")
	meta := filepath.Join(dir, "agent-a1.meta.json")
	transcript := strings.ReplaceAll(qwenFirstRequest+qwenSecondRequest, `"model":"openrouter/qwen/qwen3.7-flash",`, "")
	require.NoError(t, os.WriteFile(path, []byte(transcript), 0o644))
	require.NoError(t, os.WriteFile(meta, []byte(`{"model":"openrouter/qwen/qwen3.7-flash"}`), 0o644))
	d := dbtest.OpenTestDB(t)
	d.SetEmptyCatalogPricing(db.FallbackRateMap())
	engine := sync.NewEngine(ctx, d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentQwen: {root}}, Machine: "local"})
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	costs := map[string]int{"2026-12-15": 596, "2026-12-16": 298}
	assertQwenDailyCosts(t, d, costs)

	require.NoError(t, os.Remove(meta))
	require.NoError(t, engine.SyncPathsContext(ctx, []string{meta}))
	assertQwenDailyCosts(t, d, costs)

	// A model the metadata names again replaces the archived one.
	require.NoError(t, os.WriteFile(meta, []byte(`{"model":"example-model"}`), 0o644))
	require.NoError(t, engine.SyncPathsContext(ctx, []string{meta}))
	events, err := d.GetUsageEvents(ctx, "qwen:turn:subagent:agent-a1")
	require.NoError(t, err)
	require.Len(t, events, 2)
	for _, event := range events {
		assert.Equal(t, "example-model", event.Model)
	}
}
