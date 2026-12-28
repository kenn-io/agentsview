// ABOUTME: Tests that billed Anthropic web searches are read off usage rows
// ABOUTME: and priced at the flat per-request fee in every SQLite rollup.
package usagedb

import (
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func TestUsageRowWebSearchRequestsIgnoresUsageEvents(t *testing.T) {
	t.Parallel()
	const blob = `{"server_tool_use":{"web_search_requests":2}}`
	assert.Equal(t, 2, UsageRowWebSearchRequests("message", blob))
	assert.Zero(t, UsageRowWebSearchRequests("session", blob))
	assert.Zero(t, UsageRowWebSearchRequests("usage_event", blob))
}

func TestSessionUsageBillsWebSearchRequests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.SeedWebSearchUsage(t, d.DB, d, "claude-websearch-test", 2, "claude")

	usage, err := d.GetSessionUsage(ctx, "sess-ws", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.True(t, usage.HasCost)

	// Two messages at $0.30 of tokens each, plus two searches at $0.01.
	assert.Equal(t, money.MustParseDollars("0.62"), usage.Cost)
	require.Len(t, usage.Breakdown, 2)
	assert.Equal(t, 2, usage.Breakdown[0].WebSearchRequests)
	assert.Equal(t, money.MustParseDollars("0.32"),
		usage.Breakdown[0].Cost)
	assert.Zero(t, usage.Breakdown[1].WebSearchRequests)
	assert.Equal(t, money.MustParseDollars("0.30"),
		usage.Breakdown[1].Cost)
}

func TestSessionUsageBreakdownOmitsAbsentWebSearchRequests(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.SeedWebSearchUsage(t, d.DB, d, "claude-websearch-test", 0, "claude")

	usage, err := d.GetSessionUsage(ctx, "sess-ws", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.Len(t, usage.Breakdown, 2)

	encoded, err := json.Marshal(usage.Breakdown[0])
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "web_search_requests")
	assert.Equal(t, money.MustParseDollars("0.60"), usage.Cost)
}

func TestDailyUsageBillsWebSearchRequestsOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.SeedWebSearchUsage(t, d.DB, d, "claude-websearch-test", 2, "claude")

	result, err := d.GetDailyUsage(ctx, UsageFilter{
		From: "2026-07-01",
		To:   "2026-07-31",
	})
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("0.62"),
		result.Totals.TotalCost)
}

// A duplicate of the same Claude message must not double the fee, the same
// way it must not double the tokens.
func TestDailyUsageWebSearchFeeSurvivesDedup(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.SeedWebSearchUsage(t, d.DB, d, "claude-websearch-test", 2, "claude")

	coretest.InsertSession(t, d.DB, "sess-ws-fork", "proj1", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = new("2026-07-30T10:00:30Z")
		s.ParentSessionID = new("sess-ws")
		s.RelationshipType = "fork"
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "sess-ws-fork", Ordinal: 0,
		Role:      "assistant",
		Timestamp: "2026-07-30T10:01:00Z",
		Model:     "claude-websearch-test",
		TokenUsage: jsontext.Value(
			`{"input_tokens":100000,"output_tokens":100000,` +
				`"server_tool_use":{"web_search_requests":2}}`),
		OutputTokens:    100000,
		HasOutputTokens: true,
		ClaudeMessageID: "msg_ws_1",
		ClaudeRequestID: "req_ws_1",
	})

	result, err := d.GetDailyUsage(ctx, UsageFilter{
		From: "2026-07-01",
		To:   "2026-07-31",
	})
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("0.62"),
		result.Totals.TotalCost)
}

// An unpriced model still owes the flat fee: it is a known amount of real
// spend that does not depend on token rates. The row stays unpriced so the
// session is still reported as an incomplete estimate.
func TestSessionUsageBillsWebSearchOnUnpricedModel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.SeedWebSearchUsage(t, d.DB, d, "some-unlisted-model", 2, "claude")

	usage, err := d.GetSessionUsage(ctx, "sess-ws", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.False(t, usage.HasCost)
	assert.Equal(t, []string{"some-unlisted-model"}, usage.UnpricedModels)
	require.Len(t, usage.Breakdown, 2)
	assert.Equal(t, money.MustParseDollars("0.02"),
		usage.Breakdown[0].Cost)
	assert.False(t, usage.Breakdown[0].HasCost)
	assert.Equal(t, 2, usage.Breakdown[0].WebSearchRequests)
	assert.Equal(t, money.Money{}, usage.Breakdown[1].Cost)

	result, err := d.GetDailyUsage(ctx, UsageFilter{
		From: "2026-07-01",
		To:   "2026-07-31",
	})
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("0.02"),
		result.Totals.TotalCost)
}

// A row that carries its own reported cost is authoritative for the whole
// row, so the fee is not stacked on top of it.
func TestSessionRowCostSkipsWebSearchFeeOnReportedCost(t *testing.T) {
	t.Parallel()
	resolver := export.NewPricingResolver([]export.EffectivePricingRow{{
		ModelPattern: "claude-websearch-test",
		Rates: export.ModelRates{
			InputPerMTok:  money.MustParseDollars("1.0"),
			OutputPerMTok: money.MustParseDollars("2.0"),
		},
	}})
	row := UsageScanRow{
		UsageSource: "message",
		Model:       "claude-websearch-test",
		tokenJSON: `{"input_tokens":100000,"output_tokens":100000,` +
			`"server_tool_use":{"web_search_requests":2}}`,
		Cost: sql.NullInt64{Int64: 500_000, Valid: true},
	}
	cost, priced, contributes, err := sessionRowCost(row, resolver)
	require.NoError(t, err)
	assert.True(t, priced)
	assert.True(t, contributes)
	assert.Equal(t, money.MustParseDollars("0.50"), cost)
}
