package sync_test

import (
	"database/sql"
	"os"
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
	openCodeV2CostSession = "opencode:ses_cost"
	openCodeV2PricedModel = "synthetic-priced-model"
	openCodeV2OtherModel  = "synthetic-unpriced-model"
)

// writeOpenCodeV2CostSource writes a beta-schema OpenCode store with one v2
// session: a $0 step on a model the catalog prices (as a ChatGPT
// subscription records), a $0.25 step on a model it cannot price, and a
// completed compaction that cost $0.05 on that same model.
func writeOpenCodeV2CostSource(t *testing.T, root string) {
	t.Helper()
	schema, err := os.ReadFile("../parser/testdata/opencode_v2/beta.sql")
	require.NoError(t, err)
	writer, err := sql.Open("sqlite3", filepath.Join(root, "opencode.db"))
	require.NoError(t, err)
	defer func() { require.NoError(t, writer.Close()) }()
	_, err = writer.ExecContext(t.Context(), string(schema))
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_v2
 (id, project_id, slug, directory, version, time_created, time_updated, time_idle)
 SELECT 'ses_cost', id, 'cost', '/workspace/project-a', '2.4.0',
 1700000000000, 1700000004000, 1700000004000 FROM project LIMIT 1`)
	require.NoError(t, err)
	_, err = writer.ExecContext(t.Context(), `INSERT INTO session_message VALUES
 ('msg_c1', 'ses_cost', 'user', 1, 1700000000000, 1700000000000,
 '{"text":"Plan the change","files":[],"time":{"created":1700000000000}}'),
 ('msg_c2', 'ses_cost', 'assistant', 2, 1700000001000, 1700000001500,
 '{"agent":"build","model":{"id":"`+openCodeV2PricedModel+`","providerID":"openai"},"content":[{"type":"text","text":"First step"}],
 "cost":0,"tokens":{"input":1000,"output":100,"reasoning":0,"cache":{"read":0,"write":0}},
 "time":{"created":1700000001000,"streamed":1700000001400,"completed":1700000001500}}'),
 ('msg_c3', 'ses_cost', 'assistant', 3, 1700000002000, 1700000002500,
 '{"agent":"build","model":{"id":"`+openCodeV2OtherModel+`","providerID":"github-copilot"},"content":[{"type":"text","text":"Second step"}],
 "cost":0.25,"tokens":{"input":2000,"output":200,"reasoning":0,"cache":{"read":0,"write":0}},
 "time":{"created":1700000002000,"streamed":1700000002400,"completed":1700000002500}}'),
 ('msg_c4', 'ses_cost', 'compaction', 4, 1700000003000, 1700000004000,
 '{"status":"completed","reason":"auto","summary":"Summary of the plan","model":{"id":"`+openCodeV2OtherModel+`","providerID":"github-copilot"},
 "cost":0.05,"tokens":{"input":3000,"output":300,"reasoning":0,"cache":{"read":0,"write":0}},"time":{"created":1700000003000}}')`)
	require.NoError(t, err)
}

func priceOpenCodeV2CostModel(t *testing.T, database *archivedb.DB) {
	t.Helper()
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:  openCodeV2PricedModel,
		InputPerMTok:  money.MustParseDollars("1"),
		OutputPerMTok: money.MustParseDollars("10"),
	}}))
}

// assertOpenCodeV2RecordedCosts checks that the catalog prices the step it has
// a rate for while keeping OpenCode's $0 as evidence, and that recorded costs
// price the step and the compaction it cannot.
func assertOpenCodeV2RecordedCosts(t *testing.T, database *archivedb.DB) {
	t.Helper()
	usage, err := database.GetSessionUsage(t.Context(), openCodeV2CostSession, true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	// $0.002 (1000*$1 + 100*$10 per million) + $0.25 + $0.05.
	assert.Equal(t, money.MustParseDollars("0.302"), usage.Cost)
	assert.Empty(t, usage.UnpricedModels)
	assert.Equal(t, 600, usage.TotalOutputTokens)
	require.Len(t, usage.Breakdown, 3)
	want := []struct {
		model    string
		recorded string
		priced   bool
	}{
		{openCodeV2PricedModel, "0", false},
		{openCodeV2OtherModel, "0.25", true},
		{openCodeV2OtherModel, "0.05", true},
	}
	for i, row := range usage.Breakdown {
		assert.Equal(t, want[i].model, row.Model, "row %d", i)
		require.NotNil(t, row.RecordedCost, "row %d", i)
		assert.Equal(t, money.MustParseDollars(want[i].recorded), *row.RecordedCost, "row %d", i)
		assert.Equal(t, want[i].priced, row.RecordedCostPriced, "row %d", i)
	}
	summary, err := usagedb.SummarizeRecordedCost(usage.Breakdown)
	require.NoError(t, err)
	require.NotNil(t, summary)
	assert.Equal(t, money.MustParseDollars("0.30"), summary.Recorded)
	assert.Equal(t, 2, summary.FallbackRows)
}

func TestOpenCodeV2RecordedCostsReachUsage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeOpenCodeV2CostSource(t, root)
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), filepath.Join(t.TempDir(), "archive.db")))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })
	priceOpenCodeV2CostModel(t, database)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	messages, err := database.GetAllMessages(t.Context(), openCodeV2CostSession)
	require.NoError(t, err)
	require.Len(t, messages, 5)
	assert.True(t, messages[3].IsSystem, "compaction usage is a hidden row")
	assert.Equal(t, "assistant", messages[3].Role)
	assert.True(t, messages[4].IsCompactBoundary)
	assertOpenCodeV2RecordedCosts(t, database)
}

// Archives parsed before version 215 kept no v2 costs and no compaction usage.
// The scoped upgrade reparses unchanged OpenCode-family sources in place.
func TestOpenCodeV2CostUpgradeReparsesUnchangedSource(t *testing.T) {
	t.Parallel()
	const previous = 214
	require.ElementsMatch(t,
		[]parser.AgentType{parser.AgentOpenCode, parser.AgentKilo, parser.AgentMiMoCode, parser.AgentIcodemate},
		db.ScopedDataVersionProviders(previous, previous+1),
		"every provider sharing the OpenCode parser reparses in place")

	root := t.TempDir()
	writeOpenCodeV2CostSource(t, root)
	archivePath := filepath.Join(t.TempDir(), "archive.db")
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	priceOpenCodeV2CostModel(t, database)
	config := sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentOpenCode: {root}},
		Machine:   "local",
	}
	engine := sync.NewEngine(t.Context(), database, config)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	before, err := database.GetSessionFull(t.Context(), openCodeV2CostSession)
	require.NoError(t, err)
	require.NotNil(t, before)
	hashBefore, ok := database.GetSessionFileHash(t.Context(), openCodeV2CostSession)
	require.True(t, ok)
	engine.Close()
	require.NoError(t, database.Close())

	// Model the rows version 214 wrote, without touching the source: no
	// recorded costs and no compaction usage row.
	conn, err := sql.Open("agentsview_archive_sqlite3", archivePath)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `DELETE FROM messages WHERE session_id = ? AND ordinal = 3`, openCodeV2CostSession)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `UPDATE messages SET ordinal = 3 WHERE session_id = ? AND ordinal = 4`, openCodeV2CostSession)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `UPDATE messages SET token_usage = json_remove(token_usage, '$.recorded_cost_microdollars')
 WHERE session_id = ? AND token_usage != ''`, openCodeV2CostSession)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `UPDATE sessions SET message_count = 4, data_version = ? WHERE id = ?`, previous, openCodeV2CostSession)
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), `PRAGMA user_version = 214`)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	_, fullRebuild, _, err := db.ArchiveResyncState(t.Context(), archivePath)
	require.NoError(t, err)
	assert.False(t, fullRebuild, "version 215 must reparse OpenCode in place")

	reopened, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
	upgraded := sync.NewEngine(t.Context(), reopened, config)
	t.Cleanup(upgraded.Close)
	require.Zero(t, upgraded.SyncAll(t.Context(), nil).Failed)

	after, err := reopened.GetSessionFull(t.Context(), openCodeV2CostSession)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, before.ID, after.ID)
	assert.Equal(t, before.FilePath, after.FilePath)
	assert.Equal(t, 5, after.MessageCount)
	hashAfter, ok := reopened.GetSessionFileHash(t.Context(), openCodeV2CostSession)
	require.True(t, ok)
	assert.Equal(t, hashBefore, hashAfter)
	assert.Equal(t, db.CurrentDataVersion(), reopened.GetSessionDataVersion(t.Context(), openCodeV2CostSession))
	assertOpenCodeV2RecordedCosts(t, reopened)
	page, err := reopened.ListSessions(t.Context(), db.SessionFilter{Limit: 10, Agent: string(parser.AgentOpenCode)})
	require.NoError(t, err)
	ids := make([]string, 0, len(page.Sessions))
	for _, s := range page.Sessions {
		ids = append(ids, s.ID)
	}
	assert.Equal(t, 1, countOf(ids, openCodeV2CostSession), "the upgrade must not create a duplicate session")
}

func countOf(values []string, want string) int {
	n := 0
	for _, v := range values {
		if v == want {
			n++
		}
	}
	return n
}
