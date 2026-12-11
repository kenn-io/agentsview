//go:build pgtest

package postgres

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/storage"
)

// usageTestSchema is the schema most prepareUsageSchema callers use, so their
// databases copy one template.
const usageTestSchema = "agentsview_usage_test"

// prepareUsageSchema returns a store reading schema, newly created by
// EnsureSchema. The first call in a test starts from a copy of schema's
// template; a later call drops and recreates schema.
func prepareUsageSchema(
	t testing.TB, schema string,
) (string, *Store) {
	t.Helper()

	pgURL := testPGSchemaURL(t, schema)
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	t.Cleanup(func() { _ = pg.Close() })

	ctx := t.Context()
	if !takeFreshSchemaCopy(t, pgURL, schema) {
		_, err = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		require.NoError(t, err, "drop schema")
		require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")
	}

	store, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "NewStore")
	t.Cleanup(func() { _ = store.Close() })
	return pgURL, store
}

func TestStoreConfiguredAliasKimiPricing(t *testing.T) {
	pricing.SetConfiguredAliases(map[string]string{"gateway-kimi": "kimi-for-coding"})
	t.Cleanup(func() { pricing.SetConfiguredAliases(nil) })
	_, store := prepareUsageSchema(t, usageTestSchema)
	store.SetCustomPricing(map[string]config.CustomModelRate{"gateway-kimi": {PriceAs: "kimi-for-coding"}})
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `INSERT INTO model_pricing (model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok, cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at) VALUES ('kimi-k3',3000000,0,0,0,'2026-01-01T00:00:00Z')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `INSERT INTO sessions (id,machine,project,agent,started_at,message_count,user_message_count) VALUES ('after','test','alias-test','pi','2026-07-19T00:00:00Z',1,1)`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `INSERT INTO messages (session_id,ordinal,role,content,timestamp,model,token_usage) VALUES ('after',0,'assistant','hi','2026-07-19T00:00:00Z','gateway-kimi','{"input_tokens":1000000}')`)
	require.NoError(t, err)
	daily, err := store.GetDailyUsage(ctx, db.UsageFilter{From: "2026-07-19", To: "2026-07-19", Timezone: "UTC", Model: "gateway-kimi"})
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("3"), daily.Totals.TotalCost)
	session, err := store.GetSessionUsage(ctx, "after", true)
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("3"), session.Cost)
	report, err := store.BuildActivityReportArtifacts(ctx, db.AnalyticsFilter{Project: "alias-test", Timezone: "UTC"}, pgDayQuery(t, "2026-07-19", "UTC"), nil)
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("3"), report.Report.Totals.Cost)
}

func TestStoreGetDailyUsageUsesFallbackPricing(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'usage-fallback-001', 'test-machine', 'proj', 'claude',
			'2026-08-13T10:00:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err, "insert session")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model, token_usage
		) VALUES (
			'usage-fallback-001', 0, 'assistant', 'hi',
			'2026-08-13T10:00:00Z'::timestamptz, 2,
			'xai/grok-4.6',
			'{"input_tokens":1000000}'
		)`)
	require.NoError(t, err, "insert message")

	result, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From:     "2026-08-13",
		To:       "2026-08-13",
		Timezone: "UTC",
	})
	require.NoError(t, err, "GetDailyUsage")
	assert.Equal(t, money.MustParseDollars("4"), result.Totals.TotalCost)
	assert.Len(t, result.Daily, 1)
}

func TestStoreGetDailyUsageCodexBedrockPricing(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	for _, tt := range []struct{ model, date, cost string }{
		{"openai.gpt-5.4", "2026-09-09", "1.925"},
		{"openai.gpt-5.6-luna", "2026-07-29", "0.77"},
		{"openai.gpt-5.6-luna", "2026-07-30", "0.154"},
		{"openai.gpt-5.6-terra", "2026-07-29", "1.925"},
		{"openai.gpt-5.6-terra", "2026-07-30", "1.54"},
		{"openai.gpt-6-astra", "2026-09-09", "6.6"},
	} {
		t.Run(tt.model+"/"+tt.date, func(t *testing.T) {
			id := tt.model + ":" + tt.date
			ts := tt.date + "T12:00:00Z"
			_, err := store.DB().ExecContext(t.Context(), `
				INSERT INTO sessions (id, machine, project, agent, started_at, message_count)
				VALUES ($1, 'test-machine', 'proj', 'codex', $2::timestamptz, 1)`, id, ts)
			require.NoError(t, err)
			_, err = store.DB().ExecContext(t.Context(), `
				INSERT INTO messages (session_id, ordinal, role, content, timestamp, model, token_usage)
				VALUES ($1, 0, 'assistant', 'hi', $2::timestamptz, $3,
					'{"input_tokens":100000,"output_tokens":100000}')`, id, ts, tt.model)
			require.NoError(t, err)
			got, err := store.GetDailyUsage(t.Context(), db.UsageFilter{
				From: tt.date, To: tt.date, Timezone: "UTC", Model: tt.model,
			})
			require.NoError(t, err)
			assert.Equal(t, money.MustParseDollars(tt.cost), got.Totals.TotalCost)
			require.NotNil(t, got.Pricing)
			resolutions := got.Pricing.Models[tt.model].Resolutions
			require.Len(t, resolutions, 1)
			assert.Equal(t, "bedrock_mantle/"+tt.model, resolutions[0].PricedModel)
		})
	}
}

func TestStoreGetDailyUsageReturnsAggregateCostOverflow(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'usage-overflow', 'test-machine', 'proj', 'claude',
			'2026-07-26T12:00:00Z'::timestamptz, 1, 1
		);
		INSERT INTO usage_events (
			session_id, source, model, cost_microdollars, occurred_at, dedup_key
		) VALUES
			('usage-overflow', 'provider', 'model', 4611686018427387904,
			 '2026-07-26T12:00:00Z'::timestamptz, 'overflow-1'),
			('usage-overflow', 'provider', 'model', 4611686018427387904,
			 '2026-07-26T12:01:00Z'::timestamptz, 'overflow-2')`)
	require.NoError(t, err)

	_, err = store.GetDailyUsage(ctx, db.UsageFilter{
		From: "2026-07-26", To: "2026-07-26", Timezone: "UTC",
	})

	require.ErrorIs(t, err, money.ErrOverflow)
}

func TestStoreGetDailyUsageWithBreakdowns(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES
			('test-model-a', 1000000, 2000000, 3000000, 500000, '2026-01-01T00:00:00Z'),
			('test-model-b', 2000000, 4000000, 0, 0, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err, "insert pricing")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES
			('usage-breakdown-001', 'host-a', 'proj-a', 'claude',
			 '2026-03-12T10:00:00Z'::timestamptz, 1, 1),
			('usage-breakdown-002', 'host-b', 'proj-b', 'codex',
			 '2026-03-12T11:00:00Z'::timestamptz, 1, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES
			('usage-breakdown-001', 0, 'assistant', 'one',
			 '2026-03-12T10:00:00Z'::timestamptz, 3,
			 'test-model-a',
			 '{"input_tokens":1000000,"output_tokens":500000,"cache_creation_input_tokens":250000,"cache_read_input_tokens":250000}'),
			('usage-breakdown-002', 0, 'assistant', 'two',
			 '2026-03-12T11:00:00Z'::timestamptz, 3,
			 'test-model-b',
			 '{"input_tokens":500000,"output_tokens":250000}')`)
	require.NoError(t, err, "insert messages")

	withoutBranches, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From:       "2026-03-12",
		To:         "2026-03-12",
		Timezone:   "UTC",
		Breakdowns: true,
	})
	require.NoError(t, err, "GetDailyUsage without branch breakdowns")
	require.Len(t, withoutBranches.Daily, 1)
	assert.Empty(t, withoutBranches.Daily[0].BranchBreakdowns)
	assert.NotEmpty(t, withoutBranches.Daily[0].ProjectBreakdowns)

	result, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From:             "2026-03-12",
		To:               "2026-03-12",
		Timezone:         "UTC",
		Breakdowns:       true,
		BranchBreakdowns: true,
	})
	require.NoError(t, err, "GetDailyUsage")
	require.Len(t, result.Daily, 1)
	assert.Equal(t, withoutBranches.Totals, result.Totals)
	day := result.Daily[0]
	assert.Equal(t, 1500000, day.InputTokens)
	assert.Equal(t, 750000, day.OutputTokens)
	assert.Len(t, day.ProjectBreakdowns, 2)
	assert.Len(t, day.AgentBreakdowns, 2)
	assert.Len(t, day.ModelBreakdowns, 2)
	require.Len(t, day.MachineBreakdowns, 2)
	assert.Equal(t, "host-a", day.MachineBreakdowns[0].MachineName)
	assert.Equal(t, "host-b", day.MachineBreakdowns[1].MachineName)
	assert.Equal(t, day.TotalCost, money.MustAdd(
		day.MachineBreakdowns[0].Cost, day.MachineBreakdowns[1].Cost))
	assert.Positive(t, day.TotalCost.Microdollars)

	noCounts, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From:              "2026-03-12",
		To:                "2026-03-12",
		Timezone:          "UTC",
		SkipSessionCounts: true,
	})
	require.NoError(t, err, "GetDailyUsage skip session counts")
	assert.Equal(t, result.Totals.InputTokens, noCounts.Totals.InputTokens)
	assert.Zero(t, noCounts.SessionCounts.Total)
	assert.Nil(t, noCounts.SessionCounts.ByProject)
	assert.Nil(t, noCounts.SessionCounts.ByAgent)
}

func TestStoreGetDailyUsageAppliesPricingBandsOnlyToRequests(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok,
			output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok,
			cache_read_microdollars_per_mtok, updated_at
		) VALUES ('banded-model', 1000000, 0, 0, 0, '2026-01-01T00:00:00Z');
		INSERT INTO model_pricing_bands (
			model_pattern, above_input_tokens,
			input_microdollars_per_mtok,
			output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok,
			cache_read_microdollars_per_mtok, updated_at
		) VALUES ('banded-model', 200000, 2000000, 0, 0, 0, '2026-01-01T00:00:00Z');
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'pricing-band', 'test-machine', 'proj', 'codex',
			'2026-03-12T10:00:00Z'::timestamptz, 1, 1
		);
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model, token_usage
		) VALUES (
			'pricing-band', 0, 'assistant', 'request',
			'2026-03-12T10:00:00Z'::timestamptz, 7,
			'banded-model', '{"input_tokens":300000}'
		);
		INSERT INTO usage_events (
			session_id, source, model, input_tokens,
			occurred_at, dedup_key
		) VALUES (
			'pricing-band', 'aggregate', 'banded-model', 300000,
			'2026-03-12T10:01:00Z'::timestamptz, 'aggregate'
		)`)
	require.NoError(t, err)

	result, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From: "2026-03-12", To: "2026-03-12", Timezone: "UTC",
	})
	require.NoError(t, err)

	assert.Equal(t, 600_000, result.Totals.InputTokens)
	assert.Equal(t, money.Money{Microdollars: 900_000},
		result.Totals.TotalCost)
	require.NotNil(t, result.Pricing)
	provenance := result.Pricing.Models["banded-model"]
	require.Len(t, provenance.Resolutions, 1)
	assert.Equal(t, export.PricingApplication{
		AggregateRowCount: 1,
		Bands: []export.AppliedPricingBand{{
			AboveInputTokens: 200_000,
			RequestCount:     1,
		}},
	}, provenance.Resolutions[0].Application)
}

func TestStoreGetDailyUsagePricesGooseRequestAsRequestScoped(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()

	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok,
			output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok,
			cache_read_microdollars_per_mtok, updated_at
		) VALUES ('banded-model', 1000000, 0, 0, 0, '2026-01-01T00:00:00Z');
		INSERT INTO model_pricing_bands (
			model_pattern, above_input_tokens,
			input_microdollars_per_mtok,
			output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok,
			cache_read_microdollars_per_mtok, updated_at
		) VALUES ('banded-model', 200000, 2000000, 0, 0, 0, '2026-01-01T00:00:00Z');
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'goose:banded', 'test-machine', 'proj', 'goose',
			'2026-03-12T10:00:00Z'::timestamptz, 1, 1
		);
		INSERT INTO usage_events (
			session_id, source, model, input_tokens,
			occurred_at, dedup_key
		) VALUES (
			'goose:banded', 'goose-request', 'banded-model', 300000,
			'2026-03-12T10:01:00Z'::timestamptz, 'goose-request'
		)`)
	require.NoError(t, err)

	result, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From: "2026-03-12", To: "2026-03-12", Timezone: "UTC",
	})
	require.NoError(t, err)

	assert.Equal(t, 300_000, result.Totals.InputTokens)
	assert.Equal(t, money.Money{Microdollars: 600_000},
		result.Totals.TotalCost,
		"goose-request events must be priced per request, not at aggregate base rates")
	require.NotNil(t, result.Pricing)
	provenance := result.Pricing.Models["banded-model"]
	require.Len(t, provenance.Resolutions, 1)
	assert.Equal(t, export.PricingApplication{
		Bands: []export.AppliedPricingBand{{
			AboveInputTokens: 200_000,
			RequestCount:     1,
		}},
	}, provenance.Resolutions[0].Application)
}

func TestStoreDailyTopAndCountsDedupClaudeKeyVariants(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, requestID, sourceUUID string }{
		{"complete pair", "req-1", ""},
		{"message ID and source UUID without request ID", "", "source-1"},
		{"message ID without request ID", "", ""},
	} {
		requestID, sourceUUID := tc.requestID, tc.sourceUUID
		t.Run(tc.name, func(t *testing.T) {
			_, store := prepareUsageSchema(t, usageTestSchema)

			ctx := t.Context()
			_, err := store.DB().ExecContext(ctx, `
				INSERT INTO model_pricing (
					model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
					cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
				) VALUES ('test-model-source-daily', 1000000, 2000000, 3000000, 500000, '2026-01-01T00:00:00Z')`)
			require.NoError(t, err, "insert pricing")
			_, err = store.DB().ExecContext(ctx, `
				INSERT INTO sessions (
					id, machine, project, agent, started_at,
					message_count, user_message_count
				) VALUES
					('usage-source-daily-001', 'test-machine', 'proj-a', 'claude',
					 '2026-03-12T10:00:00Z'::timestamptz, 1, 1),
					('usage-source-daily-002', 'test-machine', 'proj-b', 'claude',
					 '2026-03-12T10:01:00Z'::timestamptz, 1, 1)`)
			require.NoError(t, err, "insert sessions")
			// The later snapshot of one response wins when output ties.
			laterInput := 2000000
			_, err = store.DB().ExecContext(ctx, `
				INSERT INTO messages (
					session_id, ordinal, role, content, timestamp, content_length,
					model, token_usage, claude_message_id, claude_request_id, source_uuid
				) VALUES
					('usage-source-daily-001', 0, 'assistant', 'one',
					 '2026-03-12T10:00:00Z'::timestamptz, 3,
					 'test-model-source-daily',
					 '{"input_tokens":1000000,"output_tokens":500000,"cache_creation_input_tokens":250000,"cache_read_input_tokens":250000}',
					 'msg-1', $1, $2),
					('usage-source-daily-002', 0, 'assistant', 'two',
					 '2026-03-12T10:01:00Z'::timestamptz, 3,
					 'test-model-source-daily',
					 $3,
					 'msg-1', $1, $2)`, requestID, sourceUUID,
				fmt.Sprintf(`{"input_tokens":%d,"output_tokens":500000,"cache_creation_input_tokens":250000,"cache_read_input_tokens":250000}`, laterInput))
			require.NoError(t, err, "insert messages")

			result, err := store.GetDailyUsage(ctx, db.UsageFilter{
				From:     "2026-03-12",
				To:       "2026-03-12",
				Timezone: "UTC",
			})
			require.NoError(t, err, "GetDailyUsage")
			require.Len(t, result.Daily, 1)
			assert.Equal(t, laterInput, result.Daily[0].InputTokens)
			assert.Equal(t, 500000, result.Daily[0].OutputTokens)

			filter := db.UsageFilter{From: "2026-03-12", To: "2026-03-12", Timezone: "UTC"}
			top, err := store.GetTopSessionsByCost(ctx, filter, 20)
			require.NoError(t, err, "GetTopSessionsByCost")
			require.Len(t, top, 1)
			assert.Equal(t, "usage-source-daily-001", top[0].SessionID)
			assert.Equal(t, laterInput, top[0].InputTokens)

			counts, err := store.GetUsageSessionCounts(ctx, filter)
			require.NoError(t, err, "GetUsageSessionCounts")
			assert.Equal(t, 1, counts.Total)
			assert.Equal(t, 1, counts.ByProject["proj-a"])
			assert.NotContains(t, counts.ByProject, "proj-b")
		})
	}
}

func TestStoreUsageAggregatesPreferCompleteClaudeSnapshotAcrossSessions(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('claude-opus-4-6', 5000000, 25000000, 6250000, 500000, '2026-01-01T00:00:00Z');
		INSERT INTO sessions (
			id, machine, project, agent, display_name, started_at,
			message_count, user_message_count
		) VALUES
		(
			'claude:daily-streamed', 'parent-machine', 'parent-project', 'parent-agent',
			'parent display',
			'2026-05-20T10:00:00Z'::timestamptz, 1, 1
		),
		(
			'agent-daily-streamed', 'child-machine', 'child-project', 'child-agent',
			'child display',
			'2026-05-20T10:31:00Z'::timestamptz, 2, 0
		);
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage, claude_message_id, claude_request_id
		) VALUES
			('claude:daily-streamed', 0, 'assistant', 'partial',
			 '2026-05-20T10:30:00Z'::timestamptz, 7,
			 'partial-model', '{"input_tokens":1000,"output_tokens":5}',
			 'msg-stream', 'req-stream'),
			('agent-daily-streamed', 0, 'assistant', 'complete',
			 '2026-05-20T10:31:00Z'::timestamptz, 8,
			 'claude-opus-4-6', '{"input_tokens":1000,"output_tokens":631}',
			 'msg-stream', 'req-stream'),
			('agent-daily-streamed', 1, 'assistant', 'next-day',
			 '2026-05-21T00:00:00Z'::timestamptz, 8,
			 'claude-opus-4-6', '{"input_tokens":1000,"output_tokens":999}',
			 'msg-stream', 'req-stream')`)
	require.NoError(t, err)

	result, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From: "2026-05-20", To: "2026-05-20", Timezone: "UTC", Breakdowns: true,
	})
	require.NoError(t, err)
	require.Len(t, result.Daily, 1)
	assert.Equal(t, 1000, result.Totals.InputTokens)
	assert.Equal(t, 631, result.Totals.OutputTokens)
	require.Len(t, result.Daily[0].ProjectBreakdowns, 1)
	assert.Equal(t, "parent-project", result.Daily[0].ProjectBreakdowns[0].Project)
	require.Len(t, result.Daily[0].AgentBreakdowns, 1)
	assert.Equal(t, "parent-agent", result.Daily[0].AgentBreakdowns[0].Agent)
	require.Len(t, result.Daily[0].MachineBreakdowns, 1)
	assert.Equal(t, "parent-machine", result.Daily[0].MachineBreakdowns[0].MachineName)

	top, err := store.GetTopSessionsByCost(ctx, db.UsageFilter{
		From: "2026-05-20", To: "2026-05-20", Timezone: "UTC",
	}, 10)
	require.NoError(t, err)
	require.Len(t, top, 1)
	assert.Equal(t, "claude:daily-streamed", top[0].SessionID)
	assert.Equal(t, "parent display", top[0].DisplayName)
	assert.Equal(t, "parent-project", top[0].Project)
	assert.Equal(t, "parent-agent", top[0].Agent)
	assert.Equal(t, "2026-05-20T10:00:00Z", top[0].StartedAt)
	assert.Equal(t, 1000, top[0].InputTokens)
	assert.Equal(t, 631, top[0].OutputTokens)

	for _, bounded := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			filter db.UsageFilter
			want   bool
		}{
			{"parent project", db.UsageFilter{ProjectLabels: []string{"parent-project"}}, true},
			{"child project", db.UsageFilter{ProjectLabels: []string{"child-project"}}, false},
			{"parent agent", db.UsageFilter{Agent: "parent-agent"}, true},
			{"child agent", db.UsageFilter{Agent: "child-agent"}, false},
			{"parent machine", db.UsageFilter{Machine: "parent-machine"}, true},
			{"child machine", db.UsageFilter{Machine: "child-machine"}, false},
			{"winning model", db.UsageFilter{Model: "claude-opus-4-6"}, true},
			{"winning model and parent project", db.UsageFilter{Model: "claude-opus-4-6", ProjectLabels: []string{"parent-project"}}, true},
			{"losing model", db.UsageFilter{Model: "partial-model"}, false},
			{"exclude winning model", db.UsageFilter{ExcludeModel: "claude-opus-4-6"}, false},
			{"exclude losing model", db.UsageFilter{ExcludeModel: "partial-model"}, true},
		} {
			t.Run(fmt.Sprintf("%s/bounded=%t", tc.name, bounded), func(t *testing.T) {
				filter := tc.filter
				filter.Timezone = "UTC"
				wantOutput := 999
				if bounded {
					filter.From, filter.To = "2026-05-20", "2026-05-20"
					wantOutput = 631
				}
				wantInput, wantCount := 1000, 1
				if !tc.want {
					wantInput, wantOutput, wantCount = 0, 0, 0
				}
				daily, err := store.GetDailyUsage(ctx, filter)
				require.NoError(t, err)
				assert.Equal(t, wantInput, daily.Totals.InputTokens)
				assert.Equal(t, wantOutput, daily.Totals.OutputTokens)
				for _, grouped := range []bool{false, true} {
					topFilter := filter
					topFilter.TopSessionsByGroup = grouped
					top, err := store.GetTopSessionsByCost(ctx, topFilter, 10)
					require.NoError(t, err)
					require.Len(t, top, wantCount)
					if tc.want {
						assert.Equal(t, "claude:daily-streamed", top[0].SessionID)
						assert.Equal(t, wantInput, top[0].InputTokens)
						assert.Equal(t, wantOutput, top[0].OutputTokens)
						if grouped {
							assert.Equal(t, "parent-machine", top[0].Machine)
							assert.Equal(t, "2026-05-20T10:00:00Z", top[0].StartedAt)
						}
					}
				}
				counts, err := store.GetUsageSessionCounts(ctx, filter)
				require.NoError(t, err)
				assert.Equal(t, wantCount, counts.Total)
				if tc.want {
					assert.Equal(t, 1, counts.ByProject["parent-project"])
					assert.NotContains(t, counts.ByProject, "child-project")
				}
			})
		}
	}
}

func TestStoreUsageRanksNumericStringClaudeSnapshot(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('claude-opus-4-6', 5000000, 25000000, 6250000, 500000, '2026-01-01T00:00:00Z');
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES
			('numeric-parent', 'test-machine', 'proj', 'claude-code',
			 '2026-05-20T10:00:00Z'::timestamptz, 1, 1),
			('numeric-child', 'test-machine', 'proj', 'claude-code',
			 '2026-05-20T10:01:00Z'::timestamptz, 1, 0);
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage, claude_message_id, claude_request_id
		) VALUES
			('numeric-parent', 0, 'assistant', 'partial',
			 '2026-05-20T10:00:00Z'::timestamptz, 7,
			 'claude-opus-4-6', '{"input_tokens":1000,"output_tokens":5}',
			 'msg-numeric-string', 'req-numeric-string'),
			('numeric-child', 0, 'assistant', 'complete',
			 '2026-05-20T10:01:00Z'::timestamptz, 8,
			 'claude-opus-4-6', '{"input_tokens":"1000","output_tokens":"631"}',
			 'msg-numeric-string', 'req-numeric-string')`)
	require.NoError(t, err)
	_, err = backfillMessageUsageCountersPG(ctx, store.DB())
	require.NoError(t, err, "store usage counters as push does")

	result, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From: "2026-05-20", To: "2026-05-20", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 1000, result.Totals.InputTokens)
	assert.Equal(t, 631, result.Totals.OutputTokens)
}

func TestPGSnapshotRankedDailyUsageRowsOrdersTimestamps(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		aTimestamp      any
		wantAttribution string
		wantSession     string
		wantInput       int
	}{
		{"later timestamp overrides session ID", "2026-05-20T10:32:00Z", "z-snapshot", "a-snapshot", 10},
		{"missing timestamp", nil, "z-snapshot", "z-snapshot", 900},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, store := prepareUsageSchema(t, usageTestSchema)
			ctx := t.Context()
			_, err := store.DB().ExecContext(ctx, `
				INSERT INTO sessions (
					id, machine, project, agent, started_at, message_count, user_message_count
				) VALUES
					('a-snapshot', 'test-machine', 'proj', 'claude', NULL, 1, 0),
					('z-snapshot', 'test-machine', 'proj', 'claude',
					 '2026-05-20T10:00:00Z'::timestamptz, 1, 0)`)
			require.NoError(t, err)
			_, err = store.DB().ExecContext(ctx, `
				INSERT INTO messages (
					session_id, ordinal, role, content, timestamp, content_length,
					model, token_usage, claude_message_id, claude_request_id
				) VALUES
					('a-snapshot', 0, 'assistant', 'one', $1, 3,
					 'claude-opus-4-6', '{"input_tokens":10,"output_tokens":100}',
					 'msg-tie', 'req-tie'),
					('z-snapshot', 0, 'assistant', 'two',
					 '2026-05-20T10:31:00Z'::timestamptz, 3,
					 'claude-opus-4-6', '{"input_tokens":900,"output_tokens":100}',
					 'msg-tie', 'req-tie')`, tc.aTimestamp)
			require.NoError(t, err)
			pb := &paramBuilder{}
			rowsSQL := pgDailyUsageRowsSQLWithWhere(pgUsageMessageEligibility, pgUsageEventEligibility)
			ranked, _ := pgSnapshotRankedDailyUsageRowsSQL(pb, rowsSQL, db.UsageFilter{}, db.PostgresQueryDialect())
			var sessionID, attributionSessionID, tokenJSON string
			err = store.DB().QueryRowContext(t.Context(), `
				SELECT session_id, snapshot_attribution_session_id, token_usage
				FROM (`+ranked+`)`, pb.args...).Scan(&sessionID, &attributionSessionID, &tokenJSON)
			require.NoError(t, err)
			assert.Equal(t, tc.wantSession, sessionID)
			assert.Equal(t, tc.wantAttribution, attributionSessionID)
			assert.JSONEq(t, fmt.Sprintf(`{"input_tokens":%d,"output_tokens":100}`, tc.wantInput), tokenJSON)
		})
	}
}

func TestStoreGetSessionUsagePricedModel(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('priced-model', 3000000, 15000000, 3750000, 300000, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err, "insert pricing")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count,
			total_output_tokens, peak_context_tokens,
			has_total_output_tokens, has_peak_context_tokens
		) VALUES (
			'codex:usage-priced', 'test-machine', 'my-project', 'codex',
			'2026-03-12T10:00:00Z'::timestamptz, 2, 1,
			1234, 56789, true, true
		)`)
	require.NoError(t, err, "insert session")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES (
			'codex:usage-priced', 1, 'assistant', 'done',
			'2026-03-12T10:01:00Z'::timestamptz, 4,
			'priced-model',
			'{"input_tokens":1000,"output_tokens":500,"cache_creation_input_tokens":200,"cache_read_input_tokens":300}'
		)`)
	require.NoError(t, err, "insert message")

	got, err := store.GetSessionUsage(ctx, "codex:usage-priced", true)
	require.NoError(t, err, "GetSessionUsage")
	require.NotNil(t, got, "GetSessionUsage result")
	assert.Equal(t, "codex:usage-priced", got.SessionID)
	assert.Equal(t, "codex", got.Agent)
	assert.Equal(t, "my-project", got.Project)
	assert.Equal(t, 1234, got.TotalOutputTokens)
	assert.Equal(t, 56789, got.PeakContextTokens)
	assert.True(t, got.HasTokenData)
	assert.True(t, got.HasCost)
	assert.Equal(t, money.MustParseDollars("0.01134"), got.Cost)
	// cost_usd is a deprecated compatibility alias for
	// cost.microdollars/1e6; PostgreSQL must report the same value as
	// SQLite and ClickHouse for the same cost (see db.CostUSDFromCost).
	require.NotNil(t, got.CostUSD)
	assert.InDelta(t, 0.01134, *got.CostUSD, 1e-9)
	assert.Equal(t, []string{"priced-model"}, got.Models)
	assert.Empty(t, got.UnpricedModels)
	require.Len(t, got.Breakdown, 1, "Breakdown")
	entry := got.Breakdown[0]
	assert.Equal(t, 1, entry.Ordinal)
	require.NotNil(t, entry.MessageOrdinal)
	assert.Equal(t, 1, *entry.MessageOrdinal)
	assert.Equal(t, "message", entry.Source)
	assert.Equal(t, "Prompt 2", entry.Label)
	assert.Equal(t, "2026-03-12T10:01:00Z", entry.Timestamp)
	assert.Equal(t, "priced-model", entry.Model)
	assert.Equal(t, 1000, entry.InputTokens)
	assert.Equal(t, 500, entry.OutputTokens)
	assert.Equal(t, 200, entry.CacheCreationInputTokens)
	assert.Equal(t, 300, entry.CacheReadInputTokens)
	assert.True(t, entry.HasCost)
	assert.Equal(t, money.MustParseDollars("0.01134"), entry.Cost)
}

func TestStoreSessionUsageRollupParity(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('rollup-model', 3000000, 15000000, 3750000, 300000, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, message_count,
			user_message_count, parent_session_id, relationship_type
		) VALUES
			('pg-rollup-root', 'test', 'project', 'codex', '2026-03-12T10:00:00Z', 1, 1, NULL, 'root'),
			('pg-rollup-continuation', 'test', 'project', 'codex', '2026-03-12T10:01:00Z', 0, 0, 'pg-rollup-root', 'continuation'),
			('pg-rollup-child', 'test', 'project', 'codex', '2026-03-12T10:02:00Z', 1, 1, 'pg-rollup-continuation', 'subagent')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage, claude_message_id, claude_request_id
		) VALUES
			('pg-rollup-root', 0, 'assistant', 'root', '2026-03-12T10:00:00Z', 4, 'rollup-model', '{"input_tokens":1000,"output_tokens":500}', 'pg-rollup-shared', 'pg-rollup-request'),
			('pg-rollup-child', 0, 'assistant', 'child', '2026-03-12T10:02:00Z', 5, 'rollup-model', '{"input_tokens":1000,"output_tokens":500}', 'pg-rollup-shared', 'pg-rollup-request'),
			('pg-rollup-child', 1, 'assistant', 'child unique', '2026-03-12T10:03:00Z', 12, 'rollup-model', '{"input_tokens":1000,"output_tokens":500}', 'pg-rollup-unique', 'pg-rollup-unique-request')`)
	require.NoError(t, err)

	rollup, err := service.GetSessionUsageRollup(ctx, store, "pg-rollup-root", false)
	require.NoError(t, err)
	require.Equal(t, 1, rollup.SubagentCount)
	require.True(t, rollup.HasCost)
	assert.Equal(t, money.MustParseDollars("0.021"), rollup.Cost)
}

func TestStoreSessionUsageRollupUsesCopilotReportedSessionCost(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('gpt-5.1', 3000000, 15000000, 3750000, 300000, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, message_count,
			user_message_count, parent_session_id, relationship_type
		) VALUES
			('pg-copilot-rollup-root', 'test', 'project', 'copilot',
			 '2026-03-12T10:00:00Z', 1, 1, NULL, 'root'),
			('pg-copilot-rollup-child', 'test', 'project', 'copilot',
			 '2026-03-12T10:02:00Z', 1, 1,
			 'pg-copilot-rollup-root', 'subagent')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (
			session_id, source, model, input_tokens, output_tokens,
			cost_microdollars, cost_status, cost_source, occurred_at, dedup_key
		) VALUES
			('pg-copilot-rollup-root', 'shutdown', 'gpt-5.1', 1000, 500,
			 NULL, '', '', '2026-03-12T10:01:00Z', 'first'),
			('pg-copilot-rollup-root', 'shutdown', 'gpt-5.1', 1000, 500,
			 30000, 'exact', 'copilot-reported', '2026-03-12T10:02:00Z', 'final'),
			('pg-copilot-rollup-child', 'provider', 'gpt-5.1', 0, 0,
			 20000, 'exact', 'provider', '2026-03-12T10:03:00Z', 'child')`)
	require.NoError(t, err)

	rollup, err := service.GetSessionUsageRollup(
		ctx, store, "pg-copilot-rollup-root", false)
	require.NoError(t, err)
	require.True(t, rollup.HasCost)
	assert.Equal(t, money.MustParseDollars("0.05"), rollup.Cost)
	for _, filter := range []db.UsageFilter{{}, {Model: " , "}, {ExcludeModel: " , "}, {Model: " , ", ExcludeModel: " , "}} {
		filter.From, filter.To, filter.Timezone = "2026-03-12", "2026-03-12", "UTC"
		daily, err := store.GetDailyUsage(ctx, filter)
		require.NoError(t, err)
		assert.Equal(t, money.MustParseDollars("0.05"), daily.Totals.TotalCost)
		top, err := store.GetTopSessionsByCost(ctx, filter, 10)
		require.NoError(t, err)
		require.Len(t, top, 2)
		assert.Equal(t, money.MustParseDollars("0.03"), top[0].Cost)
		assert.Equal(t, money.MustParseDollars("0.02"), top[1].Cost)
	}
}

func TestStoreSessionUsageRollupIncludesUntimedRows(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('gpt-5.6-luna', 3000000, 15000000, 3750000, 300000, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, message_count,
			user_message_count, parent_session_id, relationship_type
		) VALUES
			('pg-rollup-untimed-root', 'test', 'project', 'codex', '2026-03-12T10:00:00Z', 1, 1, NULL, 'root'),
			('pg-rollup-untimed-child', 'test', 'project', 'codex', '2026-03-12T10:02:00Z', 1, 1, 'pg-rollup-untimed-root', 'subagent')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES
			('pg-rollup-untimed-root', 0, 'assistant', 'root', NULL, 4, 'gpt-5.6-luna', '{"input_tokens":1000,"output_tokens":500}'),
			('pg-rollup-untimed-child', 0, 'assistant', 'child', NULL, 5, 'gpt-5.6-luna', '{"input_tokens":1000,"output_tokens":500}')`)
	require.NoError(t, err)

	rollup, err := service.GetSessionUsageRollup(ctx, store, "pg-rollup-untimed-root", false)
	require.NoError(t, err)
	require.Equal(t, 1, rollup.SubagentCount)
	require.True(t, rollup.HasCost)
	assert.Equal(t, money.MustParseDollars("0.021"), rollup.Cost)
}

func TestStoreGetSessionUsagePricesClaudeKeyVariants(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		messageID   string
		requestID   string
		sourceUUID  string
		firstOutput int
		lastOutput  int
		wantCost    string
		wantOrdinal int
	}{
		{"source_uuid", "", "", "source-1", 500, 500, "0.0175", 0},
		{"message_id", "msg-1", "", "", 5, 631, "0.020775", 1},
		{"complete_pair", "msg-1", "req-stream", "", 5, 631, "0.020775", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, store := prepareUsageSchema(t, usageTestSchema)
			ctx := t.Context()
			_, err := store.DB().ExecContext(ctx, `
				INSERT INTO model_pricing (
					model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
					cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
				) VALUES ('claude-opus-4-6', 5000000, 25000000, 6250000, 500000, '2026-01-01T00:00:00Z')`)
			require.NoError(t, err, "insert pricing")
			_, err = store.DB().ExecContext(ctx, `
				INSERT INTO sessions (
					id, machine, project, agent, started_at,
					message_count, user_message_count,
					total_output_tokens, has_total_output_tokens
				) VALUES (
					'claude:usage-source', 'test-machine', 'proj', 'claude-code',
					'2026-03-12T10:00:00Z'::timestamptz, 2, 1, $1, $2
				)`, tc.firstOutput+tc.lastOutput, tc.messageID != "")
			require.NoError(t, err, "insert session")
			_, err = store.DB().ExecContext(ctx, `
				INSERT INTO messages (
					session_id, ordinal, role, content, timestamp, content_length,
					model, token_usage, claude_message_id, claude_request_id, source_uuid
				) VALUES
					('claude:usage-source', 0, 'assistant', 'one',
					 '2026-03-12T10:01:00Z'::timestamptz, 3,
					 'claude-opus-4-6', $1, $5, $3, $4),
					('claude:usage-source', 1, 'assistant', 'two',
					 '2026-03-12T10:02:00Z'::timestamptz, 3,
					 'claude-opus-4-6', $2, $5, $3, $4)`,
				fmt.Sprintf(`{"input_tokens":1000,"output_tokens":%d}`, tc.firstOutput),
				fmt.Sprintf(`{"input_tokens":1000,"output_tokens":%d}`, tc.lastOutput),
				tc.requestID, tc.sourceUUID, tc.messageID)
			require.NoError(t, err, "insert messages")

			got, err := store.GetSessionUsage(ctx, "claude:usage-source", true)
			require.NoError(t, err, "GetSessionUsage")
			require.NotNil(t, got, "GetSessionUsage result")
			assert.Equal(t, money.MustParseDollars(tc.wantCost), got.Cost)
			require.Len(t, got.Breakdown, 1, "Breakdown")
			require.NotNil(t, got.Breakdown[0].MessageOrdinal)
			assert.Equal(t, tc.wantOrdinal, *got.Breakdown[0].MessageOrdinal)
			if tc.messageID == "" {
				assert.True(t, got.HasCost)
				assert.Equal(t, []string{"claude-opus-4-6"}, got.Models)
			} else {
				assert.Equal(t, 631, got.TotalOutputTokens)
			}
		})
	}
}

func TestStoreGetSessionUsageNoTokenRowsKeepsMetadata(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'codex:usage-empty', 'test-machine', 'quiet-project', 'codex',
			'2026-03-12T10:00:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err, "insert session")

	got, err := store.GetSessionUsage(ctx, "codex:usage-empty", true)
	require.NoError(t, err, "GetSessionUsage")
	require.NotNil(t, got, "GetSessionUsage result")
	assert.Equal(t, "codex:usage-empty", got.SessionID)
	assert.Equal(t, "codex", got.Agent)
	assert.Equal(t, "quiet-project", got.Project)
	assert.False(t, got.HasTokenData)
	assert.False(t, got.HasCost)
	assert.Zero(t, got.Cost)
	assert.Nil(t, got.CostUSD, "cost_usd must be omitted when has_cost is false")
	assert.Empty(t, got.Models)
	assert.Empty(t, got.UnpricedModels)
	assert.Empty(t, got.Breakdown)
}

func TestStoreGetSessionUsageNotFound(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	got, err := store.GetSessionUsage(t.Context(), "missing", true)
	require.NoError(t, err, "GetSessionUsage")
	assert.Nil(t, got, "GetSessionUsage")
}

func TestStoreGetTopSessionsRanksBySelectedTokenTypes(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES
			('input-heavy', 'test-machine', 'demo', 'codex',
			 '2026-02-01T12:00:00Z'::timestamptz, 1, 1),
			('output-heavy', 'test-machine', 'demo', 'codex',
			 '2026-02-01T13:00:00Z'::timestamptz, 1, 1);
		INSERT INTO usage_events (
			session_id, source, model, input_tokens, output_tokens,
			cache_creation_input_tokens, cache_read_input_tokens,
			occurred_at, dedup_key
		) VALUES
			('input-heavy', 'provider', 'model', 1000, 1, 40, 800,
			 '2026-02-01T12:01:00Z'::timestamptz, 'input-heavy'),
			('output-heavy', 'provider', 'model', 10, 50, 2, 3,
			 '2026-02-01T13:01:00Z'::timestamptz, 'output-heavy')`)
	require.NoError(t, err)

	top, err := store.GetTopSessionsByCost(ctx, db.UsageFilter{
		From:                  "2026-02-01",
		To:                    "2026-02-01",
		Timezone:              "UTC",
		TopSessionsSort:       db.TopSessionsSortTokens,
		TopSessionsTokenTypes: db.UsageTokenTypeOutput,
	}, 1)
	require.NoError(t, err)
	require.Len(t, top, 1)
	assert.Equal(t, "output-heavy", top[0].SessionID)
	assert.Equal(t, 10, top[0].InputTokens)
	assert.Equal(t, 50, top[0].OutputTokens)
	assert.Equal(t, 2, top[0].CacheCreationTokens)
	assert.Equal(t, 3, top[0].CacheReadTokens)
	assert.Equal(t, 65, top[0].TotalTokens)
}

func TestStoreGetUsageMatchingSessionCountCountsCopilotSessionsWithoutUsageRows(
	t *testing.T,
) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES
			('copilot-empty', 'test-machine', 'proj-a', 'copilot',
			 '2026-03-12T10:00:00Z'::timestamptz,
			 '2026-03-12T10:00:00Z'::timestamptz, 1, 1),
			('claude-usage', 'test-machine', 'proj-a', 'claude',
			 '2026-03-12T11:00:00Z'::timestamptz,
			 '2026-03-12T11:00:00Z'::timestamptz, 1, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES
			('copilot-empty', 0, 'assistant', 'copilot',
			 '2026-03-12T10:00:00Z'::timestamptz, 7,
			 'gpt-5.3-codex', ''),
			('claude-usage', 0, 'assistant', 'claude',
			 '2026-03-12T11:00:00Z'::timestamptz, 6,
			 'claude-sonnet-4-20250514', '{"input_tokens":1}')`)
	require.NoError(t, err, "insert messages")

	count, err := store.GetUsageMatchingSessionCount(ctx, db.UsageFilter{
		From:     "2026-03-12",
		To:       "2026-03-12",
		Timezone: "UTC",
		Agent:    "copilot",
		Model:    "gpt-5.3-codex",
	})
	require.NoError(t, err, "GetUsageMatchingSessionCount")
	assert.Equal(t, 1, count)
}

func TestStoreGetUsageMatchingSessionCountCountsCopilotSessionByMessageTimestampOutsideSessionWindow(
	t *testing.T,
) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES
			('copilot-late-message', 'test-machine', 'proj-a', 'copilot',
			 '2026-02-08T10:00:00Z'::timestamptz,
			 '2026-02-08T10:00:00Z'::timestamptz, 1, 1),
			('copilot-out-of-range', 'test-machine', 'proj-a', 'copilot',
			 '2026-02-08T10:00:00Z'::timestamptz,
			 '2026-02-08T10:00:00Z'::timestamptz, 1, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES
			('copilot-late-message', 0, 'assistant', 'copilot',
			 '2026-02-10T12:00:00Z'::timestamptz, 7,
			 'gpt-5.3-codex', ''),
			('copilot-out-of-range', 0, 'assistant', 'copilot',
			 '2026-02-08T10:00:00Z'::timestamptz, 7,
			 'gpt-5.3-codex', '')`)
	require.NoError(t, err, "insert messages")

	count, err := store.GetUsageMatchingSessionCount(ctx, db.UsageFilter{
		From:     "2026-02-10",
		To:       "2026-02-10",
		Timezone: "UTC",
		Agent:    "copilot",
	})
	require.NoError(t, err, "GetUsageMatchingSessionCount")
	assert.Equal(t, 1, count)
}

// TestStoreGetUsageMatchingSessionCountModelFilterAppliesToBoundedRow
// guards against the model/exclude-model predicate matching session-wide
// instead of on the in-range message row: a session with an out-of-range
// message on the filtered model but an in-range message on a different
// model must not match a Model filter for the out-of-range model.
func TestStoreGetUsageMatchingSessionCountModelFilterAppliesToBoundedRow(
	t *testing.T,
) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES
			('copilot-mixed-model', 'test-machine', 'proj-a', 'copilot',
			 '2026-02-08T10:00:00Z'::timestamptz,
			 '2026-02-10T12:00:00Z'::timestamptz, 2, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES
			('copilot-mixed-model', 0, 'assistant', 'copilot',
			 '2026-02-08T10:00:00Z'::timestamptz, 7,
			 'gpt-5.3-codex', ''),
			('copilot-mixed-model', 1, 'assistant', 'claude',
			 '2026-02-10T12:00:00Z'::timestamptz, 6,
			 'claude-sonnet', '')`)
	require.NoError(t, err, "insert messages")

	count, err := store.GetUsageMatchingSessionCount(ctx, db.UsageFilter{
		From:     "2026-02-10",
		To:       "2026-02-10",
		Timezone: "UTC",
		Agent:    "copilot",
		Model:    "gpt-5.3-codex",
	})
	require.NoError(t, err, "GetUsageMatchingSessionCount")
	assert.Equal(t, 0, count,
		"out-of-range message's model must not match the bounded window")
}

// TestStoreGetUsageMatchingSessionCountCountsAssistantMessageWithNoModel
// guards against gating matching-session eligibility on m.model != ”:
// some Copilot assistant messages parse before a model name is known, so
// an assistant message with an empty model must still count toward the
// matching-session total when no Model/ExcludeModel filter narrows it.
func TestStoreGetUsageMatchingSessionCountCountsAssistantMessageWithNoModel(
	t *testing.T,
) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count
		) VALUES
			('copilot-no-model', 'test-machine', 'proj-a', 'copilot',
			 '2026-02-10T10:00:00Z'::timestamptz,
			 '2026-02-10T10:00:00Z'::timestamptz, 1, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES
			('copilot-no-model', 0, 'assistant', 'copilot',
			 '2026-02-10T10:00:00Z'::timestamptz, 7,
			 '', '')`)
	require.NoError(t, err, "insert messages")

	count, err := store.GetUsageMatchingSessionCount(ctx, db.UsageFilter{
		From:     "2026-02-10",
		To:       "2026-02-10",
		Timezone: "UTC",
		Agent:    "copilot",
	})
	require.NoError(t, err, "GetUsageMatchingSessionCount")
	assert.Equal(t, 1, count,
		"assistant message with no model must still count without a model filter")
}

// TestStoreGetUsageMatchingSessionCountUnboundedMatchesBoundedSemantics
// guards against the unbounded (no From/To) branch drifting from the
// bounded branch: soft-deleted sessions and sessions without
// assistant/event activity must not count, and empty-model assistant
// messages must survive an ExcludeModel filter, exactly as on the
// bounded path.
func TestStoreGetUsageMatchingSessionCountUnboundedMatchesBoundedSemantics(
	t *testing.T,
) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, ended_at,
			message_count, user_message_count, deleted_at
		) VALUES
			('copilot-live', 'test-machine', 'proj-a', 'copilot',
			 '2026-03-01T10:00:00Z'::timestamptz,
			 '2026-03-01T10:00:00Z'::timestamptz, 1, 1, NULL),
			('copilot-trashed', 'test-machine', 'proj-a', 'copilot',
			 '2026-03-01T10:00:00Z'::timestamptz,
			 '2026-03-01T10:00:00Z'::timestamptz, 1, 1,
			 '2026-03-02T00:00:00Z'::timestamptz),
			('copilot-user-only', 'test-machine', 'proj-a', 'copilot',
			 '2026-03-01T10:00:00Z'::timestamptz,
			 '2026-03-01T10:00:00Z'::timestamptz, 1, 1, NULL)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES
			('copilot-live', 0, 'assistant', 'copilot',
			 '2026-03-01T10:00:00Z'::timestamptz, 7,
			 '', ''),
			('copilot-trashed', 0, 'assistant', 'copilot',
			 '2026-03-01T10:00:00Z'::timestamptz, 7,
			 'gpt-5.3-codex', ''),
			('copilot-user-only', 0, 'user', 'hello',
			 '2026-03-01T10:00:00Z'::timestamptz, 5,
			 '', '')`)
	require.NoError(t, err, "insert messages")

	unbounded := db.UsageFilter{Timezone: "UTC", Agent: "copilot"}
	count, err := store.GetUsageMatchingSessionCount(ctx, unbounded)
	require.NoError(t, err, "GetUsageMatchingSessionCount unbounded")
	assert.Equal(t, 1, count,
		"soft-deleted and assistant-less sessions must not count unbounded")

	bounded := unbounded
	bounded.From = "2026-03-01"
	bounded.To = "2026-03-01"
	boundedCount, err := store.GetUsageMatchingSessionCount(ctx, bounded)
	require.NoError(t, err, "GetUsageMatchingSessionCount bounded")
	assert.Equal(t, count, boundedCount,
		"bounded and unbounded requests must match the same sessions")

	excluded := unbounded
	excluded.ExcludeModel = "gpt-5.3-codex"
	excludedCount, err := store.GetUsageMatchingSessionCount(ctx, excluded)
	require.NoError(t, err, "GetUsageMatchingSessionCount exclude-model")
	assert.Equal(t, 1, excludedCount,
		"empty-model assistant message must survive an ExcludeModel filter")
}

func TestPostgresUsageQueriesUnionUsageEvents(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES
			('claude-sonnet-4-20250514', 1000000, 1000000, 1000000, 1000000, '2026-01-01T00:00:00Z'),
			('gpt-5.4', 1000000, 1000000, 1000000, 1000000, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err, "insert pricing")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES
			('claude-msg', 'test-machine', 'proj-a', 'claude',
			 '2026-05-14T09:00:00Z'::timestamptz, 1, 1),
			('hermes-event', 'test-machine', 'proj-b', 'hermes',
			 '2026-05-14T10:00:00Z'::timestamptz, 1, 1),
			('hermes-event-2', 'test-machine', 'proj-b', 'hermes',
			 '2026-05-14T10:10:00Z'::timestamptz, 1, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES
			('claude-msg', 0, 'assistant', 'one',
			 '2026-05-14T09:05:00Z'::timestamptz, 3,
			 'claude-sonnet-4-20250514',
			 '{"input_tokens":100,"output_tokens":40}')`)
	require.NoError(t, err, "insert message")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (
			session_id, source, model, input_tokens, output_tokens,
			cache_read_input_tokens, occurred_at, dedup_key
		) VALUES
			('hermes-event', 'session', 'gpt-5.4', 300, 70, 20,
			 '2026-05-14T10:05:00Z'::timestamptz, 'shared-key'),
			('hermes-event-2', 'session', 'gpt-5.4', 50, 5, 0,
			 '2026-05-14T10:10:00Z'::timestamptz, 'shared-key')`)
	require.NoError(t, err, "insert usage event")

	filter := db.UsageFilter{
		From:       "2026-05-14",
		To:         "2026-05-14",
		Timezone:   "UTC",
		Breakdowns: true,
	}
	result, err := store.GetDailyUsage(ctx, filter)
	require.NoError(t, err, "GetDailyUsage")
	assert.Equal(t, 450, result.Totals.InputTokens)
	assert.Equal(t, 115, result.Totals.OutputTokens)
	assert.Equal(t, 20, result.Totals.CacheReadTokens)
	assert.Len(t, result.Daily[0].AgentBreakdowns, 2)

	top, err := store.GetTopSessionsByCost(ctx, filter, 10)
	require.NoError(t, err, "GetTopSessionsByCost")
	require.Len(t, top, 3)
	assert.Equal(t, "hermes-event", top[0].SessionID)
	assert.Equal(t, 390, top[0].TotalTokens)

	counts, err := store.GetUsageSessionCounts(ctx, filter)
	require.NoError(t, err, "GetUsageSessionCounts")
	assert.Equal(t, 3, counts.Total)
	assert.Equal(t, 2, counts.ByAgent["hermes"])
	assert.Equal(t, 2, counts.ByProject["proj-b"])
}

func TestPostgresUsagePreservesSessionSummaryUsageEventTokens(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	rawInput := db.MaxPlausibleTokens + 250_000
	rawOutput := db.MaxPlausibleTokens + 500_000
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('summary-event-model', 1000000, 2000000, 0, 0, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err, "insert pricing")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count,
			total_output_tokens, peak_context_tokens,
			has_total_output_tokens, has_peak_context_tokens
		) VALUES (
			'hermes-summary', 'test-machine', 'proj', 'hermes',
			'2026-05-14T10:00:00Z'::timestamptz, 1, 1,
			$1, $2, true, true
		)`, rawOutput, rawInput)
	require.NoError(t, err, "insert session")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (
			session_id, message_ordinal, source, model, input_tokens,
			output_tokens, occurred_at, dedup_key
		) VALUES (
			'hermes-summary', 0, 'session', 'summary-event-model', $1, $2,
			'2026-05-14T10:05:00Z'::timestamptz, 'session:hermes-summary'
		)`, rawInput, rawOutput)
	require.NoError(t, err, "insert usage event")

	daily, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From:     "2026-05-14",
		To:       "2026-05-14",
		Timezone: "UTC",
	})
	require.NoError(t, err, "GetDailyUsage")
	require.Len(t, daily.Daily, 1, "daily entries")
	assert.Equal(t, rawInput, daily.Totals.InputTokens, "daily input")
	assert.Equal(t, rawOutput, daily.Totals.OutputTokens, "daily output")

	usage, err := store.GetSessionUsage(ctx, "hermes-summary", true)
	require.NoError(t, err, "GetSessionUsage")
	require.NotNil(t, usage, "session usage")
	assert.Equal(t, rawOutput, usage.TotalOutputTokens)
	assert.Equal(t, rawInput, usage.PeakContextTokens)
	require.True(t, usage.HasCost, "HasCost")
	wantCost, err := money.CostPerMillion([]money.RatedTokens{
		{Tokens: int64(rawInput), Rate: money.MustParseDollars("1")},
		{Tokens: int64(rawOutput), Rate: money.MustParseDollars("2")},
	})
	require.NoError(t, err)
	assert.Equal(t, wantCost, usage.Cost, "session cost")
	require.Len(t, usage.Breakdown, 1, "Breakdown")
	entry := usage.Breakdown[0]
	assert.Equal(t, "session", entry.Source)
	assert.Equal(t, "Step 1", entry.Label)
	require.NotNil(t, entry.MessageOrdinal)
	assert.Equal(t, 0, *entry.MessageOrdinal)
	assert.Equal(t, rawInput, entry.InputTokens)
	assert.Equal(t, rawOutput, entry.OutputTokens)
	assert.True(t, entry.HasCost)
	assert.Equal(t, wantCost, entry.Cost, "breakdown cost")
}

func TestPostgresUsageCostsMessageReasoningTokens(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('reasoning-model', 1000000, 2000000, 0, 0, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err, "insert pricing")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'pg-message-reasoning', 'test-machine', 'proj', 'codex',
			'2026-05-14T10:00:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err, "insert session")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model, token_usage
		) VALUES (
			'pg-message-reasoning', 0, 'assistant', 'done',
			'2026-05-14T10:30:00Z'::timestamptz, 4,
			'reasoning-model',
			'{"input_tokens":1000,"output_tokens":0,"reasoning_tokens":3000000000}'
		)`)
	require.NoError(t, err, "insert message")

	daily, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From:     "2026-05-14",
		To:       "2026-05-14",
		Timezone: "UTC",
	})
	require.NoError(t, err, "GetDailyUsage")
	require.Len(t, daily.Daily, 1, "daily entries")
	assert.Equal(t, 1000, daily.Totals.InputTokens)
	assert.Zero(t, daily.Totals.OutputTokens)
	assert.Equal(t, money.MustParseDollars("4.001"), daily.Totals.TotalCost)

	usage, err := store.GetSessionUsage(ctx, "pg-message-reasoning", true)
	require.NoError(t, err, "GetSessionUsage")
	require.NotNil(t, usage)
	assert.True(t, usage.HasCost)
	assert.Equal(t, money.MustParseDollars("4.001"), usage.Cost)
}

func TestStoreGetDailyUsageSkipsCursorUsageForTerminationFilter(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count, termination_status
		) VALUES (
			'clean-session', 'test-machine', 'proj', 'claude',
			'2026-05-14T10:00:00Z'::timestamptz, 1, 1, 'clean'
		)`)
	require.NoError(t, err, "insert session")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp,
			content_length, model, token_usage
		) VALUES (
			'clean-session', 0, 'assistant', 'one',
			'2026-05-14T10:30:00Z'::timestamptz, 3,
			'claude-sonnet-4-20250514',
			'{"input_tokens":100,"output_tokens":40}'
		)`)
	require.NoError(t, err, "insert message")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO cursor_usage_events (
			occurred_at, model, kind, input_tokens, output_tokens,
			cache_read_tokens, charged_microdollars, cursor_token_fee_microdollars,
			user_id, user_email, dedup_key
		) VALUES (
			'2026-05-14T10:05:00Z'::timestamptz,
			'claude-4.6-opus-high-thinking',
			'USAGE_EVENT_KIND_USAGE_BASED',
			1234, 567, 8901, 156600, 33200,
			'152683922', 'member@example.com', 'cursor:termination'
		)`)
	require.NoError(t, err, "insert cursor usage")

	result, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From:        "2026-05-14",
		To:          "2026-05-14",
		Timezone:    "UTC",
		Termination: "clean",
	})
	require.NoError(t, err, "GetDailyUsage clean termination")
	require.Len(t, result.Daily, 1, "daily entries")
	assert.Equal(t, 100, result.Totals.InputTokens, "InputTokens")
	assert.Equal(t, 40, result.Totals.OutputTokens, "OutputTokens")
	assert.Equal(t, 1, result.SessionCounts.Total, "SessionCounts.Total")
}

func TestPushSyncsModelPricingToPostgres(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, "agentsview")

	local := testDB(t)
	require.NoError(t, local.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:         "test-model-sync",
		InputPerMTok:         money.MustParseDollars("1.5"),
		OutputPerMTok:        money.MustParseDollars("2.5"),
		CacheCreationPerMTok: money.MustParseDollars("3.5"),
		CacheReadPerMTok:     money.MustParseDollars("0.5"),
		Bands: []db.PricingBand{{
			AboveInputTokens:     200_000,
			InputPerMTok:         money.MustParseDollars("3"),
			OutputPerMTok:        money.MustParseDollars("5"),
			CacheCreationPerMTok: money.MustParseDollars("7"),
			CacheReadPerMTok:     money.MustParseDollars("1"),
		}},
	}}), "UpsertModelPricing")

	ps, err := New(t.Context(), pgURL, "agentsview", local, "test-machine", true, storage.PusherOptions{})
	require.NoError(t, err, "New")
	defer ps.Close()

	_, err = ps.Push(t.Context(), false, nil)
	require.NoError(t, err, "Push")

	store, err := NewStore(t.Context(), pgURL, "agentsview", true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	rows, err := store.DB().QueryContext(t.Context(), `
		SELECT model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok
		FROM model_pricing
		WHERE model_pattern = 'test-model-sync'`)
	require.NoError(t, err, "query pricing")
	defer rows.Close()

	require.True(t, rows.Next(), "expected synced pricing row")
	var (
		model                                   string
		input, output, cacheCreation, cacheRead int64
	)
	require.NoError(t, rows.Scan(
		&model, &input, &output, &cacheCreation, &cacheRead,
	), "scan pricing")
	assert.Equal(t, "test-model-sync", model)
	assert.Equal(t, int64(1_500_000), input)
	assert.Equal(t, int64(2_500_000), output)
	assert.Equal(t, int64(3_500_000), cacheCreation)
	assert.Equal(t, int64(500_000), cacheRead)
	require.NoError(t, rows.Close())

	var (
		threshold                                               int
		bandInput, bandOutput, bandCacheCreation, bandCacheRead int64
		firstUpdatedAt                                          time.Time
	)
	require.NoError(t, store.DB().QueryRowContext(t.Context(), `
		SELECT b.above_input_tokens,
			b.input_microdollars_per_mtok,
			b.output_microdollars_per_mtok,
			b.cache_creation_microdollars_per_mtok,
			b.cache_read_microdollars_per_mtok,
			p.updated_at
		FROM model_pricing_bands b
		JOIN model_pricing p USING (model_pattern)
		WHERE b.model_pattern = 'test-model-sync'`).Scan(
		&threshold, &bandInput, &bandOutput,
		&bandCacheCreation, &bandCacheRead, &firstUpdatedAt,
	))
	assert.Equal(t, 200_000, threshold)
	assert.Equal(t, int64(3_000_000), bandInput)
	assert.Equal(t, int64(5_000_000), bandOutput)
	assert.Equal(t, int64(7_000_000), bandCacheCreation)
	assert.Equal(t, int64(1_000_000), bandCacheRead)
	_, err = store.DB().ExecContext(t.Context(), `
		UPDATE model_pricing SET updated_at = NULL
		WHERE model_pattern = 'test-model-sync'`)
	require.NoError(t, err, "set unknown pricing revision")

	require.NoError(t, local.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:         "test-model-sync",
		InputPerMTok:         money.MustParseDollars("1.5"),
		OutputPerMTok:        money.MustParseDollars("2.5"),
		CacheCreationPerMTok: money.MustParseDollars("3.5"),
		CacheReadPerMTok:     money.MustParseDollars("0.5"),
	}}), "remove local pricing bands")
	_, err = ps.Push(t.Context(), false, nil)
	require.NoError(t, err, "push band removal")

	var bandCount int
	require.NoError(t, store.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM model_pricing_bands
		WHERE model_pattern = 'test-model-sync'`).Scan(&bandCount))
	assert.Zero(t, bandCount)
	var secondUpdatedAt time.Time
	require.NoError(t, store.DB().QueryRowContext(t.Context(), `
		SELECT updated_at FROM model_pricing
		WHERE model_pattern = 'test-model-sync'`).Scan(&secondUpdatedAt))
	assert.True(t, secondUpdatedAt.After(firstUpdatedAt),
		"band removal must advance the parent pricing revision")
}

func TestPushRetiresOpenRouterPricingRows(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, "agentsview")

	local := testDB(t)
	require.NoError(t, local.ReconcileModelPricing(
		[]db.ModelPricing{{
			ModelPattern: "minimax/minimax-m3",
			InputPerMTok: money.MustParseDollars("9"),
			Bands: []db.PricingBand{{
				AboveInputTokens: 1000,
				InputPerMTok:     money.MustParseDollars("10"),
			}},
		}},
		nil,
		db.PricingMeta{
			Key:   pricing.OpenRouterModelsMetaKey,
			Value: `["minimax/minimax-m3"]`,
		},
	))
	ps, err := New(t.Context(), pgURL, "agentsview", local, "test-machine", true, storage.PusherOptions{})
	require.NoError(t, err, "New")
	defer ps.Close()
	_, err = ps.Push(t.Context(), false, nil)
	require.NoError(t, err, "first push")

	// LiteLLM now covers the model: the local refresh retires the
	// OpenRouter row and rewrites the ownership list.
	require.NoError(t, local.ReconcileModelPricing(
		[]db.ModelPricing{{
			ModelPattern: "minimax/MiniMax-M3",
			InputPerMTok: money.MustParseDollars("2"),
		}},
		[]string{"minimax/minimax-m3"},
		db.PricingMeta{Key: pricing.OpenRouterModelsMetaKey, Value: `[]`},
	))
	_, err = ps.Push(t.Context(), false, nil)
	require.NoError(t, err, "second push")

	store, err := NewStore(t.Context(), pgURL, "agentsview", true)
	require.NoError(t, err, "NewStore")
	defer store.Close()
	var patterns []string
	rows, err := store.DB().QueryContext(t.Context(), `
		SELECT model_pattern FROM model_pricing
		WHERE model_pattern IN ('minimax/minimax-m3', 'minimax/MiniMax-M3')
		ORDER BY model_pattern`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var pattern string
		require.NoError(t, rows.Scan(&pattern))
		patterns = append(patterns, pattern)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"minimax/MiniMax-M3"}, patterns,
		"retired row deleted, replacement pushed")

	var bandCount int
	require.NoError(t, store.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM model_pricing_bands
		WHERE model_pattern = 'minimax/minimax-m3'`).Scan(&bandCount))
	assert.Zero(t, bandCount, "retired row's bands deleted")

	var meta string
	require.NoError(t, store.DB().QueryRowContext(t.Context(), `
		SELECT value FROM pricing_meta WHERE key = $1`,
		pricing.OpenRouterModelsMetaKey).Scan(&meta))
	assert.Equal(t, `[]`, meta, "ownership list mirrored by value")
}

func TestPushFallsBackToBuiltinPricingWhenLocalTableEmpty(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, "agentsview")

	// An empty pricing table is the condition under test.
	local := dbtest.OpenTestDB(t)
	ps, err := New(t.Context(), pgURL, "agentsview", local, "test-machine", true, storage.PusherOptions{})
	require.NoError(t, err, "New")
	defer ps.Close()

	_, err = ps.Push(t.Context(), false, nil)
	require.NoError(t, err, "Push")

	store, err := NewStore(t.Context(), pgURL, "agentsview", true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	rows, err := store.DB().QueryContext(t.Context(), `
		SELECT model_pattern
		FROM model_pricing
		ORDER BY model_pattern`)
	require.NoError(t, err, "query pricing")
	defer rows.Close()

	var models []string
	for rows.Next() {
		var model string
		require.NoError(t, rows.Scan(&model), "scan model")
		models = append(models, model)
	}
	require.NoError(t, rows.Err(), "rows err")
	joined := strings.Join(models, ",")
	assert.Contains(t, joined, "claude-sonnet-4-20250514",
		"fallback pricing not synced")
}

func TestStoreGetSessionUsage_CopilotExplicitCost(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'copilot:s1', 'test-machine', 'proj', 'copilot',
			'2026-03-12T10:00:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err, "insert session")

	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (
			session_id, source, model, input_tokens, output_tokens, cost_microdollars, occurred_at
		) VALUES (
			'copilot:s1', 'api', 'gpt-4', 1000, 500, 100000, '2026-03-12T10:00:00Z'::timestamptz
		)`)
	require.NoError(t, err, "insert usage event")

	u, err := store.GetSessionUsage(ctx, "copilot:s1", true)
	require.NoError(t, err, "GetSessionUsage")
	require.NotNil(t, u, "usage is nil")
	assert.True(t, u.HasCost, "HasCost")
	assert.Equal(t, money.MustParseDollars("0.10"), u.Cost, "Cost")
	assert.Equal(t, 10.0, u.AICredits, "AICredits")
}

func TestStoreGetSessionUsage_CopilotReportedCost(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'copilot:reported', 'test-machine', 'proj', 'copilot',
			'2026-03-12T10:00:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (
			session_id, source, model, input_tokens, output_tokens,
			cost_microdollars, cost_status, cost_source, occurred_at, dedup_key
		) VALUES
			('copilot:reported', 'shutdown', 'gpt-4', 1000, 500,
			 NULL, '', '', '2026-03-12T10:01:00Z'::timestamptz, 'segment-1'),
			('copilot:reported', 'shutdown', 'gpt-4', 1000, 500,
			 27500, 'exact', 'copilot-reported',
			 '2026-03-13T10:02:00Z'::timestamptz, 'segment-2')`)
	require.NoError(t, err)

	usage, err := store.GetSessionUsage(ctx, "copilot:reported", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, money.MustParseDollars("0.0275"), usage.Cost)
	assert.InDelta(t, 0.0275/0.01, usage.AICredits, 1e-9)
	require.Len(t, usage.Breakdown, 2)
	assert.Equal(t, money.MustParseDollars("0.01375"), usage.Breakdown[0].Cost)
	assert.Equal(t, money.MustParseDollars("0.01375"), usage.Breakdown[1].Cost)
	assert.Equal(t, usage.Cost,
		money.MustAdd(usage.Breakdown[0].Cost, usage.Breakdown[1].Cost))

	daily, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From: "2026-03-12", To: "2026-03-13", Timezone: "UTC",
	})
	require.NoError(t, err)
	require.Len(t, daily.Daily, 2)
	assert.Equal(t, money.MustParseDollars("0.01375"), daily.Daily[0].TotalCost)
	assert.Equal(t, money.MustParseDollars("0.01375"), daily.Daily[1].TotalCost)
	for _, day := range daily.Daily {
		require.Len(t, day.ModelBreakdowns, 1)
		assert.Equal(t, day.TotalCost, day.ModelBreakdowns[0].Cost)
	}
	assert.Equal(t, money.MustParseDollars("0.0275"), daily.Totals.TotalCost)
	assert.InDelta(t, 2.75, daily.Totals.CopilotAICredits, 1e-9,
		"credits derive from the authoritative reported cost")
	require.NotNil(t, daily.Pricing)
	assert.Equal(t, export.CostSourceMixed, daily.Pricing.CostSource,
		"authoritative reported cost must surface in pricing provenance")
	assert.Equal(t, export.CostSourceComputed,
		daily.Pricing.Models["gpt-4"].CostSource)

	branchOnly, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From: "2026-03-12", To: "2026-03-13", Timezone: "UTC",
		BranchBreakdowns: true,
	})
	require.NoError(t, err)
	require.Len(t, branchOnly.Daily, 2)
	for _, day := range branchOnly.Daily {
		assert.Empty(t, day.AgentBreakdowns,
			"branch-only requests do not populate agent breakdowns")
		assert.NotEmpty(t, day.BranchBreakdowns)
	}
	assert.InDelta(t, 2.75, branchOnly.Totals.CopilotAICredits, 1e-9,
		"branch-only credits derive from the agent-keyed usage accumulator")
}

func TestStoreGetSessionUsage_CopilotCostOnlyReported(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'copilot:cost-only', 'test-machine', 'proj', 'copilot',
			'2026-03-12T10:00:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (
			session_id, source, model, input_tokens, output_tokens,
			cost_microdollars, cost_status, cost_source, occurred_at, dedup_key
		) VALUES (
			'copilot:cost-only', 'shutdown', 'copilot', 0, 0,
			17500, 'exact', 'copilot-reported',
			'2026-03-12T10:01:00Z'::timestamptz, 'cost-only'
		)`)
	require.NoError(t, err)

	u, err := store.GetSessionUsage(ctx, "copilot:cost-only", true)
	require.NoError(t, err)
	require.NotNil(t, u)
	assert.True(t, u.HasCost)
	assert.Equal(t, money.MustParseDollars("0.0175"), u.Cost)
	assert.False(t, u.HasTokenData,
		"a cost-only reported row is not token data")
	assert.Empty(t, u.Models,
		"a cost-only carrier row must not surface a model")
	assert.Zero(t, u.BreakdownCount)
	assert.Empty(t, u.Breakdown)
}

func TestStoreGetSessionUsage_CopilotUnpricedNoCost(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'copilot:s2', 'test-machine', 'proj', 'copilot',
			'2026-03-12T10:00:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err, "insert session")

	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (
			session_id, source, model, input_tokens, output_tokens, occurred_at
		) VALUES (
			'copilot:s2', 'api', 'local-model', 1000, 500, '2026-03-12T10:00:00Z'::timestamptz
		)`)
	require.NoError(t, err, "insert usage event")

	u, err := store.GetSessionUsage(ctx, "copilot:s2", true)
	require.NoError(t, err, "GetSessionUsage")
	require.NotNil(t, u, "usage is nil")
	assert.False(t, u.HasCost, "HasCost should be false")
	assert.Zero(t, u.Cost, "Cost should be zero when unpriced")
	assert.Equal(t, 0.0, u.AICredits, "AICredits should be 0 when unpriced")
}

// TestStoreSessionUsageWithSubagentsParity pins PostgreSQL parity for the
// presentation-time subagent rollup: combined totals, cross-transcript
// deduplication of a shared claude_message_id/claude_request_id pair, and
// breakdown rows tagged with the subagent they came from.
func TestStoreSessionUsageWithSubagentsParity(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)
	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO model_pricing (
			model_pattern, input_microdollars_per_mtok, output_microdollars_per_mtok,
			cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok, updated_at
		) VALUES ('test-opus', 2000000, 10000000, 0, 0, '2026-01-01T00:00:00Z')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at, message_count,
			user_message_count, parent_session_id, relationship_type,
			total_output_tokens, has_total_output_tokens
		) VALUES
			('pg-sub-parent', 'test', 'project', 'claude', '2026-05-20T09:00:00Z', 3, 1, NULL, '', 705, true),
			('agent-pg-a', 'test', 'project', 'claude', '2026-05-20T09:01:00Z', 2, 0, 'pg-sub-parent', 'subagent', 1500, true),
			('agent-pg-b', 'test', 'project', 'claude', '2026-05-20T09:02:00Z', 1, 0, 'pg-sub-parent', 'subagent', 100, true),
			('agent-pg-dedup-only', 'test', 'project', 'claude', '2026-05-20T09:03:00Z', 1, 0, 'pg-sub-parent', 'subagent', 500, true)`)
	require.NoError(t, err)
	// agent-pg-a's second row repeats the parent's turn under the same
	// message identity, the way a sidechain transcript echoes it.
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage, claude_message_id, claude_request_id
		) VALUES
			('pg-sub-parent', 0, 'assistant', 'work', '2026-05-20T10:00:00Z', 4, 'test-opus', '{"input_tokens":1000,"output_tokens":5}', 'm-1', 'req-m-1'),
			('pg-sub-parent', 1, 'assistant', 'work', '2026-05-20T10:00:10Z', 4, 'test-opus', '{"input_tokens":1000,"output_tokens":500}', 'm-1', 'req-m-1'),
			('agent-pg-a', 0, 'assistant', 'work', '2026-05-20T10:01:00Z', 4, 'test-opus', '{"input_tokens":2000,"output_tokens":1000}', 'm-2', 'req-m-2'),
			('agent-pg-a', 1, 'assistant', 'work', '2026-05-20T10:02:00Z', 4, 'test-opus', '{"input_tokens":1000,"output_tokens":500}', 'm-1', 'req-m-1'),
			('agent-pg-b', 0, 'assistant', 'work', '2026-05-20T10:03:00Z', 4, 'test-opus', '{"input_tokens":500,"output_tokens":100}', 'm-3', 'req-m-3'),
			('agent-pg-dedup-only', 0, 'assistant', 'work', '2026-05-20T10:04:00Z', 4, 'test-opus', '{"input_tokens":1000,"output_tokens":500}', 'm-1', 'req-m-1')`)
	require.NoError(t, err)
	// This message contributes to the parser's stored output total but has
	// no raw token_usage payload, so it is intentionally absent from cost
	// rows and the usage breakdown.
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage, output_tokens, has_output_tokens
		) VALUES
			('pg-sub-parent', 2, 'assistant', 'output-only', '2026-05-20T10:00:30Z', 11, 'test-opus', '', 200, true)`)
	require.NoError(t, err)

	own, err := store.GetSessionUsage(ctx, "pg-sub-parent", true)
	require.NoError(t, err)
	require.NotNil(t, own)
	assert.Equal(t, money.MustParseDollars("0.007"), own.Cost,
		"the own-session path stays own-session")
	assert.Equal(t, 700, own.TotalOutputTokens)
	assert.Zero(t, own.SubagentCount)
	rowSet, err := store.GetSessionUsageRows(ctx, []string{
		"pg-sub-parent", "agent-pg-a", "agent-pg-b", "agent-pg-dedup-only",
	})
	require.NoError(t, err)
	require.Len(t, rowSet.Rows, 3)
	assert.Equal(t, map[string]int{
		"pg-sub-parent": 505, "agent-pg-a": 1500,
		"agent-pg-b": 100, "agent-pg-dedup-only": 500,
	}, rowSet.RawOutputTokensBySession)
	assert.Equal(t, map[string]struct{}{
		"pg-sub-parent": {}, "agent-pg-a": {}, "agent-pg-dedup-only": {},
	}, rowSet.DiscardedContributingSessions)
	assert.Equal(t, "pg-sub-parent", rowSet.Rows[2].SessionID)
	assert.Equal(t, []string{
		"agent-pg-a", "agent-pg-b", "agent-pg-dedup-only",
	}, []string{
		rowSet.Rows[0].SourceSessionID,
		rowSet.Rows[1].SourceSessionID,
		rowSet.Rows[2].SourceSessionID,
	})

	got, err := service.SessionUsageWithSubagents(ctx, store, "pg-sub-parent", true)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, 3, got.SubagentCount)
	assert.False(t, got.HasCost,
		"the output-only parent tokens make the combined cost incomplete")
	assert.Zero(t, got.Cost)
	assert.Equal(t, 3, got.BreakdownCount)
	require.Len(t, got.Breakdown, 3)
	assert.Equal(t, []string{"agent-pg-a", "agent-pg-b", "agent-pg-dedup-only"}, []string{
		got.Breakdown[0].SubagentSessionID,
		got.Breakdown[1].SubagentSessionID,
		got.Breakdown[2].SubagentSessionID,
	})
	assert.Equal(t, "message", got.Breakdown[0].Source)
	assert.Equal(t, 2000, got.Breakdown[0].InputTokens)
	assert.Equal(t, 1000, got.Breakdown[0].OutputTokens)
	// The stored aggregates sum to 2805. Removing the incomplete 5-token
	// streaming snapshot and the two 500-token echoes, while preserving the
	// parent's output-only 200, yields 1800.
	assert.Equal(t, 1800, got.TotalOutputTokens,
		"output tokens are deduplicated without dropping output-only messages")
	assert.True(t, got.HasTokenData)
}

// TestStoreGetSessionUsage_CodebuffCostOnlyReported pins the
// PostgreSQL aggregator acceptance for Codebuff/Freebuff's
// parser-emitted cost-only usage event. The Codebuff parser
// (internal/parser/codebuff.go) attributes the session cost
// to the agent template (e.g. "base2-deepseek") rather than
// the agent name so the per-model breakdown in the usage
// report stays granular. The PG aggregator must accept that
// non-empty Model value and surface the cost unchanged.
// Without this pin, a future change that hard-codes the
// accepted model name would silently drop template-attributed
// codebuff/freebuff rows.
func TestStoreGetSessionUsage_CodebuffCostOnlyReported(t *testing.T) {
	t.Parallel()
	_, store := prepareUsageSchema(t, usageTestSchema)

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, started_at,
			message_count, user_message_count
		) VALUES (
			'codebuff:cost-only', 'test-machine', 'proj', 'codebuff',
			'2026-07-15T10:00:00Z'::timestamptz, 1, 1
		)`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (
			session_id, source, model, input_tokens, output_tokens,
			cost_microdollars, cost_status, cost_source, occurred_at, dedup_key
		) VALUES (
			'codebuff:cost-only', 'session', 'base2-deepseek', 0, 0,
			5000, 'reported', 'session',
			'2026-07-15T10:05:00Z'::timestamptz, 'session:codebuff:cost-only'
		)`)
	require.NoError(t, err)

	u, err := store.GetSessionUsage(ctx, "codebuff:cost-only", true)
	require.NoError(t, err)
	require.NotNil(t, u)
	assert.True(t, u.HasCost,
		"a codebuff cost-only event must surface HasCost")
	assert.Equal(t, money.Money{Microdollars: 5000}, u.Cost,
		"the reported cost must flow through unchanged")
	assert.Equal(t, []string{"base2-deepseek"}, u.Models,
		"the parser-attributed template name must surface in Models")
}

// TestStoreGetDailyUsageBranchBreakdowns guards the (project, branch)
// accumulator against a real Postgres server.
func TestStoreGetDailyUsageBranchBreakdowns(t *testing.T) {
	_, store := prepareUsageSchema(t, "agentsview_usage_branch_test")

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, git_branch, started_at,
			message_count, user_message_count
		) VALUES
			('usage-branch-001', 'test-machine', 'proj-a', 'claude', 'main',
			 '2026-03-12T10:00:00Z'::timestamptz, 1, 1),
			('usage-branch-002', 'test-machine', 'proj-a', 'claude', 'feature-x',
			 '2026-03-12T10:05:00Z'::timestamptz, 1, 1),
			('usage-branch-003', 'test-machine', 'proj-b', 'claude', 'main',
			 '2026-03-12T10:10:00Z'::timestamptz, 1, 1),
			('usage-branch-004', 'test-machine', 'proj-a', 'claude', '',
			 '2026-03-12T10:15:00Z'::timestamptz, 1, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES
			('usage-branch-001', 0, 'assistant', 'one',
			 '2026-03-12T10:00:00Z'::timestamptz, 3, 'test-model-a',
			 '{"input_tokens":100000}'),
			('usage-branch-002', 0, 'assistant', 'two',
			 '2026-03-12T10:05:00Z'::timestamptz, 3, 'test-model-a',
			 '{"input_tokens":200000}'),
			('usage-branch-003', 0, 'assistant', 'three',
			 '2026-03-12T10:10:00Z'::timestamptz, 3, 'test-model-a',
			 '{"input_tokens":300000}'),
			('usage-branch-004', 0, 'assistant', 'four',
			 '2026-03-12T10:15:00Z'::timestamptz, 3, 'test-model-a',
			 '{"input_tokens":400000}')`)
	require.NoError(t, err, "insert messages")

	result, err := store.GetDailyUsage(ctx, db.UsageFilter{
		From:             "2026-03-12",
		To:               "2026-03-12",
		Timezone:         "UTC",
		Breakdowns:       true,
		BranchBreakdowns: true,
	})
	require.NoError(t, err, "GetDailyUsage")
	require.Len(t, result.Daily, 1)

	byKey := map[db.BranchInfo]db.BranchBreakdown{}
	for _, b := range result.Daily[0].BranchBreakdowns {
		byKey[db.BranchInfo{Project: b.Project, Branch: b.Branch}] = b
	}
	require.Len(t, byKey, 4, "one bucket per distinct (project, branch)")
	assert.Equal(t, 100000,
		byKey[db.BranchInfo{Project: "proj-a", Branch: "main"}].InputTokens)
	assert.Equal(t, 200000,
		byKey[db.BranchInfo{Project: "proj-a", Branch: "feature-x"}].InputTokens)
	assert.Equal(t, 300000,
		byKey[db.BranchInfo{Project: "proj-b", Branch: "main"}].InputTokens,
		"proj-b/main is distinct from proj-a/main")
	assert.Equal(t, 400000,
		byKey[db.BranchInfo{Project: "proj-a", Branch: ""}].InputTokens,
		"empty branch bucket")
}

// TestStoreGetDailyUsageExcludeGitBranchFilter guards the (project, branch)
// exclude predicate against a real Postgres server.
func TestStoreGetDailyUsageExcludeGitBranchFilter(t *testing.T) {
	_, store := prepareUsageSchema(t, "agentsview_usage_exbranch_test")

	ctx := t.Context()
	_, err := store.DB().ExecContext(ctx, `
		INSERT INTO sessions (
			id, machine, project, agent, git_branch, started_at,
			message_count, user_message_count
		) VALUES
			('usage-exbranch-001', 'test-machine', 'proj-a', 'claude', 'main',
			 '2026-03-12T10:00:00Z'::timestamptz, 1, 1),
			('usage-exbranch-002', 'test-machine', 'proj-a', 'claude', 'feature-x',
			 '2026-03-12T10:05:00Z'::timestamptz, 1, 1),
			('usage-exbranch-003', 'test-machine', 'proj-b', 'claude', 'main',
			 '2026-03-12T10:10:00Z'::timestamptz, 1, 1)`)
	require.NoError(t, err, "insert sessions")
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (
			session_id, ordinal, role, content, timestamp, content_length,
			model, token_usage
		) VALUES
			('usage-exbranch-001', 0, 'assistant', 'one',
			 '2026-03-12T10:00:00Z'::timestamptz, 3, 'test-model-a',
			 '{"input_tokens":100000}'),
			('usage-exbranch-002', 0, 'assistant', 'two',
			 '2026-03-12T10:05:00Z'::timestamptz, 3, 'test-model-a',
			 '{"input_tokens":200000}'),
			('usage-exbranch-003', 0, 'assistant', 'three',
			 '2026-03-12T10:10:00Z'::timestamptz, 3, 'test-model-a',
			 '{"input_tokens":300000}')`)
	require.NoError(t, err, "insert messages")

	tests := []struct {
		name             string
		excludeGitBranch string
		wantInput        int
	}{
		{
			name:             "single pair excluded, same-named branch stays",
			excludeGitBranch: db.EncodeBranchFilterToken("proj-a", "main"),
			wantInput:        500000,
		},
		{
			name: "multiple pairs excluded",
			excludeGitBranch: db.EncodeBranchFilterToken("proj-a", "main") +
				"\x1e" + db.EncodeBranchFilterToken("proj-b", "main"),
			wantInput: 200000,
		},
		{
			name:             "malformed token excludes nothing",
			excludeGitBranch: "no-separator-here",
			wantInput:        600000,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := store.GetDailyUsage(ctx, db.UsageFilter{
				From:             "2026-03-12",
				To:               "2026-03-12",
				Timezone:         "UTC",
				ExcludeGitBranch: tt.excludeGitBranch,
			})
			require.NoError(t, err, "GetDailyUsage")
			assert.Equal(t, tt.wantInput, result.Totals.InputTokens)
		})
	}
}
