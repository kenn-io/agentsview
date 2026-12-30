package usagedb

import (
	"encoding/json/jsontext"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func TestRecordUsageFactsPricingSeparatesReportedAndBilledProvenance(t *testing.T) {
	t.Parallel()
	resolver := export.NewPricingResolver([]export.EffectivePricingRow{{
		ModelPattern: "model",
		Rates:        export.ModelRates{OutputPerMTok: money.Money{Microdollars: 1_000_000}},
	}})
	_, err := recordUsageFactsPricing(resolver, usageFactsGroup{
		Agent: "posit-assistant", ProviderID: "positai", Model: "model", PricedModel: "model",
		ReportedCount: 1, ComputedAggregateCount: 1,
	})
	require.NoError(t, err)
	block, err := resolver.BuildBlock()
	require.NoError(t, err)
	resolutions := block.Models["model"].Resolutions
	require.Len(t, resolutions, 2)
	asserted := map[int64]bool{}
	for _, resolution := range resolutions {
		asserted[resolution.OutputCostPerMTok.Microdollars] = true
	}
	if !asserted[1_000_000] || !asserted[1_100_000] {
		require.Failf(t, "reported and billed provenance merged", "%#v", resolutions)
	}
}

func TestRecordUsageFactsPricingSkipsUnusedOverflowingReportedRate(t *testing.T) {
	t.Parallel()
	resolver := export.NewPricingResolver([]export.EffectivePricingRow{{
		ModelPattern: "model",
		Rates:        export.ModelRates{OutputPerMTok: money.Money{Microdollars: math.MaxInt64}},
	}})
	_, err := recordUsageFactsPricing(resolver, usageFactsGroup{
		Agent: "posit-assistant", ProviderID: "positai", Model: "model", PricedModel: "model",
		ReportedCount: 1,
	})
	require.NoError(t, err)
	block, err := resolver.BuildBlock()
	require.NoError(t, err)
	require.Contains(t, block.Models, "model")
	resolutions := block.Models["model"].Resolutions
	require.Len(t, resolutions, 1)
	asserted := resolutions[0].OutputCostPerMTok.Microdollars
	require.Equal(t, int64(math.MaxInt64), asserted)
}

func TestAssembleDailyUsageFactsPropagatesBillingError(t *testing.T) {
	t.Parallel()
	resolver := export.NewPricingResolver([]export.EffectivePricingRow{{
		ModelPattern: "model",
		Rates:        export.ModelRates{OutputPerMTok: money.Money{Microdollars: math.MaxInt64}},
	}})
	_, err := New((&db.DB{})).AssembleDailyUsageFacts(
		t.Context(), UsageFilter{}, usageFactsResult{
			Groups: []usageFactsGroup{{
				Agent: "posit-assistant", ProviderID: "positai", Model: "model", PricedModel: "model",
				ComputedAggregateCount: 1,
			}},
		}, resolver)
	require.Error(t, err)
	require.ErrorContains(t, err, "recording daily usage pricing")
}

func TestPositBillingPublicAPIReproduction(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "repro-model",
		InputPerMTok: money.MustParseDollars("1"),
	}}))
	coretest.InsertSession(t, d.DB, "posit-repro", "repro", func(s *db.Session) {
		s.Agent = "posit-assistant"
		s.StartedAt = new("2024-06-15T10:00:00Z")
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "posit-repro", Ordinal: 0,
		Role: "assistant", Timestamp: "2024-06-15T10:30:00Z",
		Model: "repro-model", ProviderID: "positai",
		TokenUsage: jsontext.Value(`{"input_tokens":1000000}`),
	})
	coretest.InsertSession(t, d.DB, "plain-repro", "repro", func(s *db.Session) {
		s.Agent = "claude"
		s.StartedAt = new("2024-06-15T10:00:00Z")
	})
	coretest.InsertMessages(t, d.DB, db.Message{
		SessionID: "plain-repro", Ordinal: 0,
		Role: "assistant", Timestamp: "2024-06-15T10:30:00Z",
		Model: "repro-model", TokenUsage: jsontext.Value(`{"input_tokens":1000000}`),
	})
	filter := UsageFilter{
		From: "2024-06-01", To: "2024-06-30", Breakdowns: true,
	}
	for range 2 {
		result, err := d.GetDailyUsage(t.Context(), filter)
		require.NoError(t, err)
		require.Len(t, result.Daily, 1)
		costs := make(map[string]money.Money, len(result.Daily[0].AgentBreakdowns))
		for _, breakdown := range result.Daily[0].AgentBreakdowns {
			costs[breakdown.Agent] = breakdown.Cost
		}
		require.Equal(t, money.MustParseDollars("1.1"), costs["posit-assistant"])
		require.Equal(t, money.MustParseDollars("1"), costs["claude"])
		t.Logf("observed cost: posit=$%.6f", float64(costs["posit-assistant"].Microdollars)/1_000_000)
		t.Logf("observed non-Posit cost: $%.6f", float64(costs["claude"].Microdollars)/1_000_000)
	}
}

func TestPositBillingUsesProviderPerUsageRow(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "mixed-provider-model",
		InputPerMTok: money.MustParseDollars("1"),
	}}))
	coretest.InsertSession(t, d.DB, "mixed-provider", "repro", func(s *db.Session) {
		s.Agent = "posit-assistant"
		s.StartedAt = new("2024-06-15T10:00:00Z")
	})
	coretest.InsertMessages(t, d.DB,
		db.Message{
			SessionID: "mixed-provider", Ordinal: 0, Role: "assistant",
			Timestamp: "2024-06-15T10:30:00Z", Model: "mixed-provider-model",
			ProviderID: "positai",
			TokenUsage: jsontext.Value(`{"input_tokens":1000000}`),
		},
		db.Message{
			SessionID: "mixed-provider", Ordinal: 1, Role: "assistant",
			Timestamp: "2024-06-15T10:31:00Z", Model: "mixed-provider-model",
			ProviderID: "anthropic",
			TokenUsage: jsontext.Value(`{"input_tokens":1000000}`),
		},
	)

	usage, err := d.GetSessionUsage(t.Context(), "mixed-provider", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.Equal(t, money.MustParseDollars("2.1"), usage.Cost)

	daily, err := d.GetDailyUsage(t.Context(), UsageFilter{
		From: "2024-06-01", To: "2024-06-30", Timezone: "UTC",
	})
	require.NoError(t, err)
	require.Len(t, daily.Daily, 1)
	require.Equal(t, money.MustParseDollars("2.1"), daily.Totals.TotalCost)
}

func TestRecordUsageFactsPricingBulkCounts(t *testing.T) {
	t.Parallel()
	resolver := export.NewPricingResolver([]export.EffectivePricingRow{{
		ModelPattern: "model", Rates: export.ModelRates{
			InputPerMTok: money.Money{Microdollars: 1_000_000},
			Bands:        []export.PricingBand{{AboveInputTokens: 100, InputPerMTok: money.Money{Microdollars: 2_000_000}}},
		},
	}})
	_, err := recordUsageFactsPricing(resolver, usageFactsGroup{Model: "model", PricedModel: "model", ComputedRequestCount: 7, BaseRequestCount: 7, ComputedAggregateCount: 3, ReportedCount: 2})
	require.NoError(t, err)
	_, err = recordUsageFactsPricing(resolver, usageFactsGroup{Model: "model", PricedModel: "model", ComputedRequestCount: 5, BandThreshold: new(100)})
	require.NoError(t, err)
	block, err := resolver.BuildBlock()
	require.NoError(t, err)
	rate := block.Models["model"].Resolutions[0]
	require.NotNil(t, rate.Application)
	require.Equal(t, 7, rate.Application.BaseRequestCount)
	require.Equal(t, 3, rate.Application.AggregateRowCount)
	require.Len(t, rate.Application.Bands, 1)
	require.Equal(t, 5, rate.Application.Bands[0].RequestCount)
}

func TestCopilotMissingRatesStayWithTheirAgentAndSession(t *testing.T) {
	database := testDB(t)
	groups := []usageFactsGroup{
		{SessionID: "other", Agent: "claude", Date: "2026-08-10", PricingTimestamp: "2026-08-10T12:00:00Z", Model: "shared", PricedModel: "shared", ComputedAggregateCount: 1, InputTokens: 10},
		{SessionID: "priced", Agent: "copilot", Date: "2026-08-11", PricingTimestamp: "2026-08-11T12:00:00Z", Model: "shared", PricedModel: "shared-priced", RateOK: true, ComputedAggregateCount: 1, InputTokens: 10},
		{SessionID: "recorded", Agent: "copilot", Date: "2026-08-11", Model: "recorded", ReportedCount: 1, CostMicrodollars: 10000},
		{SessionID: "covered", Agent: "copilot", Date: "2026-08-11", Model: "unknown", ComputedAggregateCount: 1, InputTokens: 10},
		{SessionID: "covered", Agent: "copilot", Date: "2026-08-11", Model: "shutdown", AuthoritativeCostMicrodollars: new(int64(20000))},
	}
	daily, err := database.AssembleDailyUsageFacts(t.Context(), UsageFilter{}, usageFactsResult{Groups: groups}, export.NewPricingResolver([]export.EffectivePricingRow{{ModelPattern: "shared-priced"}}))
	require.NoError(t, err)
	require.Empty(t, daily.Totals.CopilotUnpricedModels)
	require.InDelta(t, 3, daily.Totals.CopilotAICredits, 1e-9)
}
