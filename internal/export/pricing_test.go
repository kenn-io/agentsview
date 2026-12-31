package export

import (
	"encoding/json/v2"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/money"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
)

func TestPricingResolverConfiguredAliasUsesTargetLadder(t *testing.T) {
	pricingpkg.SetConfiguredAliases(map[string]string{"gpt-5.6-luna": "ai21.j2-mid-v1"})
	t.Cleanup(func() { pricingpkg.SetConfiguredAliases(nil) })
	embedded := pricingpkg.EmbeddedGenAIDocument()
	resolver := NewPricingResolver([]EffectivePricingRow{
		{ModelPattern: "ai21.j2-mid-v1", Rates: ModelRates{InputPerMTok: money.MustParseDollars("12.50"), Source: PricingRowSourceFetched}},
		{GenAI: embedded.Prices, GenAIVersion: embedded.Version, GenAISource: PricingRowSourceEmbedded},
	})
	model, lookup := resolver.ResolveAt("gpt-5.6-luna", "gpt-5.6-luna", time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	require.True(t, lookup.OK)
	assert.Equal(t, "ai21.j2-mid-v1", model)
	assert.Equal(t, money.MustParseDollars("12.50"), lookup.Rates.InputPerMTok)

	pricingpkg.SetConfiguredAliases(map[string]string{"gpt-5.6-luna": "missing-model"})
	_, lookup = resolver.ResolveAt("gpt-5.6-luna", "gpt-5.6-luna", time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	assert.False(t, lookup.OK)

	pricingpkg.SetConfiguredAliases(map[string]string{"gateway-kimi": "kimi-for-coding"})
	resolver = NewPricingResolver([]EffectivePricingRow{
		{ModelPattern: pricingpkg.KimiK26Canonical, Rates: ModelRates{InputPerMTok: money.MustParseDollars("2"), Source: PricingRowSourceFetched}},
		{ModelPattern: pricingpkg.KimiK3Canonical, Rates: ModelRates{InputPerMTok: money.MustParseDollars("3"), Source: PricingRowSourceFetched}},
	})
	for _, at := range []time.Time{{}, pricingpkg.KimiModelEraCutoff.Add(-time.Second), pricingpkg.KimiModelEraCutoff} {
		canonical := pricingpkg.CanonicalModelForDate("kimi-for-coding", at)
		wantModel, want := resolver.ResolveAt("kimi-for-coding", canonical, at)
		gotModel, got := resolver.ResolveAt("gateway-kimi", "gateway-kimi", at)
		require.True(t, want.OK)
		assert.Equal(t, wantModel, gotModel)
		assert.Equal(t, want, got)
	}
	pricingpkg.SetConfiguredAliases(map[string]string{"gateway-fixed": "k2d6-agent", "gateway-custom": "internal-model"})
	resolver = NewPricingResolver([]EffectivePricingRow{
		{ModelPattern: pricingpkg.KimiK26Canonical, Rates: ModelRates{InputPerMTok: money.MustParseDollars("2"), Source: PricingRowSourceFetched}},
		{ModelPattern: "internal-model", Rates: ModelRates{InputPerMTok: money.MustParseDollars("7"), Source: PricingRowSourceCustom}},
	})
	_, fixed := resolver.ResolveAt("gateway-fixed", "gateway-fixed", time.Time{})
	require.True(t, fixed.OK)
	assert.Equal(t, money.MustParseDollars("2"), fixed.Rates.InputPerMTok)
	_, custom := resolver.ResolveAt("gateway-custom", "gateway-custom", time.Time{})
	require.True(t, custom.OK)
	assert.Equal(t, money.MustParseDollars("7"), custom.Rates.InputPerMTok)
}

func TestPricingResolverExactCustomRateBeatsConfiguredAlias(t *testing.T) {
	pricingpkg.SetConfiguredAliases(map[string]string{"foo": "gpt-6-sol"})
	t.Cleanup(func() { pricingpkg.SetConfiguredAliases(nil) })
	resolver := NewPricingResolver([]EffectivePricingRow{
		{ModelPattern: "gateway/foo", Rates: ModelRates{Source: PricingRowSourceCustom}},
		{ModelPattern: "gpt-6-sol", Rates: ModelRates{InputPerMTok: money.MustParseDollars("9"), Source: PricingRowSourceFetched}},
	})
	_, lookup := resolver.ResolveAt("gateway/foo", "gateway/foo", time.Time{})
	require.True(t, lookup.OK)
	assert.Zero(t, lookup.Rates.InputPerMTok.Microdollars)
}

func TestPricingResolverCopyReplayAndResolvedBandIsolation(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{
		{ModelPattern: "gateway/foo", Rates: ModelRates{Source: PricingRowSourceCustom, Bands: []PricingBand{{AboveInputTokens: 100}}}},
	})
	first := resolver.Copy()
	_, copied := first.Resolve("gateway/foo", "gateway/foo")
	first.RecordResolvedComputedRequest("gateway/foo", "gateway/foo", copied, 200, 0, 0)
	first.RecordResolvedReported("gateway/foo", "gateway/foo", copied)
	first.RecordUnattributedReported()
	records, unattributed := first.RecordedCounts()
	replayed := resolver.Copy()
	replayed.ReplayRecordedCounts(records, unattributed)
	want, err := first.BuildBlock()
	require.NoError(t, err)
	got, err := replayed.BuildBlock()
	require.NoError(t, err)
	require.Equal(t, want, got)
	copied.Rates.Bands[0].AboveInputTokens = 999
	_, again := resolver.Resolve("gateway/foo", "gateway/foo")
	require.Equal(t, 100, again.Rates.Bands[0].AboveInputTokens)
}

func TestPricingResolverUsesHistoricalGenAIPricesBeforeFlatFallback(t *testing.T) {
	embedded := pricingpkg.EmbeddedGenAIDocument()
	genAI := EffectivePricingRow{
		GenAI: embedded.Prices, GenAIVersion: embedded.Version,
		GenAISource: PricingRowSourceEmbedded,
	}
	flat := EffectivePricingRow{
		ModelPattern: "gpt-5.6-luna",
		Rates: ModelRates{
			InputPerMTok: money.MustParseDollars("9"),
			Source:       PricingRowSourceFetched,
		},
	}
	resolver := NewPricingResolver([]EffectivePricingRow{flat, genAI})

	beforeModel, before := resolver.ResolveAt(
		"gpt-5.6-luna", "gpt-5.6-luna",
		time.Date(2026, 7, 29, 23, 59, 59, 0, time.UTC),
	)
	afterModel, after := resolver.ResolveAt(
		"gpt-5.6-luna", "gpt-5.6-luna",
		time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
	)

	require.True(t, before.OK)
	require.True(t, after.OK)
	assert.Equal(t, "gpt-5.6-luna", beforeModel)
	assert.Equal(t, "gpt-5.6-luna", afterModel)
	assert.Equal(t, money.MustParseDollars("1"), before.Rates.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("6"), before.Rates.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("0.2"), after.Rates.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("1.2"), after.Rates.OutputPerMTok)

	_, withoutTimestamp := resolver.Resolve("gpt-5.6-luna", "gpt-5.6-luna")
	require.True(t, withoutTimestamp.OK)
	assert.Equal(t, money.MustParseDollars("9"), withoutTimestamp.Rates.InputPerMTok,
		"usage without an event timestamp falls back to the flat catalog")

	resolver.RecordResolvedComputed("gpt-5.6-luna", beforeModel, before)
	resolver.RecordResolvedComputed("gpt-5.6-luna", afterModel, after)
	block, err := resolver.BuildBlock()
	require.NoError(t, err)
	resolutions := block.Models["gpt-5.6-luna"].Resolutions
	require.Len(t, resolutions, 2)
	assert.ElementsMatch(t, []money.Money{
		money.MustParseDollars("1"),
		money.MustParseDollars("0.2"),
	}, []money.Money{
		resolutions[0].InputCostPerMTok,
		resolutions[1].InputCostPerMTok,
	})

	custom := EffectivePricingRow{
		ModelPattern: "gpt-5.6-luna",
		Rates: ModelRates{
			InputPerMTok: money.MustParseDollars("7"),
			Source:       PricingRowSourceCustom,
		},
	}
	_, customLookup := NewPricingResolver(
		[]EffectivePricingRow{flat, genAI, custom},
	).ResolveAt(
		"gpt-5.6-luna", "gpt-5.6-luna",
		time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
	)
	require.True(t, customLookup.OK)
	assert.Equal(t, money.MustParseDollars("7"), customLookup.Rates.InputPerMTok)
	assert.Equal(t, PricingRowSourceCustom, customLookup.Rates.Source)
}

func TestPricingResolverUsesHistoricalGenAIPricesForEffortTierSuffix(t *testing.T) {
	embedded := pricingpkg.EmbeddedGenAIDocument()
	resolver := NewPricingResolver([]EffectivePricingRow{
		{
			ModelPattern: "gpt-5.6-luna",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("9"),
				Source:       PricingRowSourceFetched,
			},
		},
		{
			GenAI: embedded.Prices, GenAIVersion: embedded.Version,
			GenAISource: PricingRowSourceEmbedded,
		},
	})

	pricedModel, lookup := resolver.ResolveAt(
		"gpt-5-6-luna-high", "gpt-5-6-luna-high",
		time.Date(2026, 7, 29, 23, 59, 59, 0, time.UTC),
	)

	require.True(t, lookup.OK)
	assert.Equal(t, "gpt-5-6-luna-high", pricedModel)
	assert.Equal(t, money.MustParseDollars("1"), lookup.Rates.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("6"), lookup.Rates.OutputPerMTok)
}

func TestPricingResolverUsesGenAIOnlyBaseForEffortTierSuffix(t *testing.T) {
	genAI, err := pricingpkg.ParseGenAIPrices([]byte(`[
		{
			"id": "genai-only",
			"name": "GenAI Only",
			"api_pattern": "https://example.invalid",
			"model_match": {"starts_with": "only-model"},
			"models": [{
				"id": "only-model",
				"match": {"equals": "only-model"},
				"prices": {"input_mtok": 2, "output_mtok": 8}
			}]
		}
	]`))
	require.NoError(t, err)
	resolver := NewPricingResolver([]EffectivePricingRow{{
		GenAI: genAI, GenAISource: PricingRowSourceEmbedded,
	}})

	pricedModel, lookup := resolver.ResolveAt(
		"only-model-high", "only-model-high",
		time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
	)

	assert.Equal(t, "only-model-high", pricedModel)
	require.True(t, lookup.OK)
	assert.Equal(t, money.MustParseDollars("2"), lookup.Rates.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("8"), lookup.Rates.OutputPerMTok)
}

func TestPricingResolverGenAIProviderQualifiedAliases(t *testing.T) {
	genAI, err := pricingpkg.ParseGenAIPrices([]byte(`[
		{
			"id": "anthropic",
			"name": "Anthropic",
			"api_pattern": "https://example.invalid",
			"model_match": {"contains": "claude"},
			"models": [
				{"id": "claude-x", "match": {"ends_with": "claude-x"},
				 "prices": {"input_mtok": 3}},
				{"id": "claude-y", "match": {"ends_with": "claude-y"},
				 "prices": {"input_mtok": 5}}
			]
		}
	]`))
	require.NoError(t, err)
	resolver := NewPricingResolver([]EffectivePricingRow{{
		GenAI: genAI, GenAISource: PricingRowSourceEmbedded,
	}})
	at := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		reported   string
		canonical  string
		wantPriced string
		wantInput  string
	}{
		{"known provider prefix", "anthropic/claude-x", "", "anthropic/claude-x", "3"},
		{"canonical before reported", "claude-y", "anthropic/claude-x", "anthropic/claude-x", "3"},
		{"unknown provider prefix matches full name", "proxy/claude-y", "", "proxy/claude-y", "5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pricedModel, lookup := resolver.ResolveAt(tt.reported, tt.canonical, at)
			require.True(t, lookup.OK)
			assert.Equal(t, tt.wantPriced, pricedModel)
			assert.Equal(t, money.MustParseDollars(tt.wantInput), lookup.Rates.InputPerMTok)
		})
	}
}

func TestPricingResolverBuildBlockUsesRecordedLookup(t *testing.T) {
	updatedAt := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	resolver := NewPricingResolver([]EffectivePricingRow{{
		ModelPattern: "claude-test",
		Rates: ModelRates{
			InputPerMTok:      money.MustParseDollars("3"),
			OutputPerMTok:     money.MustParseDollars("15"),
			CacheWritePerMTok: money.MustParseDollars("3.75"),
			CacheReadPerMTok:  money.MustParseDollars("0.30"),
			UpdatedAt:         &updatedAt,
			Source:            PricingRowSourceFetched,
		},
	}})

	lookup := resolver.Lookup("claude-test-20260703")
	require.True(t, lookup.OK)
	require.Equal(t, "claude-test", lookup.Pattern)
	cost, err := lookup.Rates.CostForTokens(
		1_000_000, 2_000_000, 500_000, 3_000_000, 0, 4_000_000)
	require.NoError(t, err)

	resolver.RecordComputed("claude-test-20260703", lookup)
	block, err := resolver.BuildBlock()
	require.NoError(t, err)

	require.Contains(t, block.Models, "claude-test-20260703")
	model := onlyPricingResolution(
		t, block.Models["claude-test-20260703"])
	require.NotNil(t, model.MatchedPattern)
	assert.Equal(t, lookup.Pattern, *model.MatchedPattern)
	assert.Equal(t, lookup.Rates.InputPerMTok, model.InputCostPerMTok)
	assert.Equal(t, lookup.Rates.OutputPerMTok, model.OutputCostPerMTok)
	assert.Equal(t, lookup.Rates.CacheWritePerMTok, model.CacheWriteCostPerMTok)
	assert.Equal(t, lookup.Rates.CacheReadPerMTok, model.CacheReadCostPerMTok)
	assert.Equal(t, money.MustParseDollars("45.45"), cost)
}

func TestPricingResolverResolvePrefersExactCustomReportedModel(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{
		{
			ModelPattern: "kimi-for-coding",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("7"),
				Source:       PricingRowSourceCustom,
			},
		},
		{
			ModelPattern: "moonshot/kimi-k3",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("2"),
				Source:       PricingRowSourceFetched,
			},
		},
	})

	pricedModel, lookup := resolver.Resolve(
		"kimi-for-coding", "moonshot/kimi-k3")

	assert.Equal(t, "kimi-for-coding", pricedModel)
	require.True(t, lookup.OK)
	assert.Equal(t, "kimi-for-coding", lookup.Pattern)
	assert.Equal(t, money.MustParseDollars("7"), lookup.Rates.InputPerMTok)
}

func TestPricingResolverResolveUsesCanonicalWithoutExactCustom(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{
		{
			ModelPattern: "kimi-for-coding",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("9"),
				Source:       PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "moonshot/kimi-k3",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("2"),
				Source:       PricingRowSourceFetched,
			},
		},
	})

	pricedModel, lookup := resolver.Resolve(
		"kimi-for-coding", "moonshot/kimi-k3")

	assert.Equal(t, "moonshot/kimi-k3", pricedModel)
	require.True(t, lookup.OK)
	assert.Equal(t, "moonshot/kimi-k3", lookup.Pattern)
	assert.Equal(t, money.MustParseDollars("2"), lookup.Rates.InputPerMTok)
}

func TestPricingResolverResolveAtPrefersNormalizedCanonicalCustomOverGenAI(
	t *testing.T,
) {
	embedded := pricingpkg.EmbeddedGenAIDocument()
	resolver := NewPricingResolver([]EffectivePricingRow{
		{
			ModelPattern: "gpt-5-6-luna",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("7"),
				Source:       PricingRowSourceCustom,
			},
		},
		{
			GenAI: embedded.Prices, GenAIVersion: embedded.Version,
			GenAISource: PricingRowSourceEmbedded,
		},
	})

	pricedModel, lookup := resolver.ResolveAt(
		"luna-runtime-alias", "gpt-5.6-luna",
		time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
	)

	assert.Equal(t, "gpt-5.6-luna", pricedModel)
	require.True(t, lookup.OK)
	assert.Equal(t, "gpt-5-6-luna", lookup.Pattern)
	assert.Equal(t, money.MustParseDollars("7"), lookup.Rates.InputPerMTok)
	assert.Equal(t, PricingRowSourceCustom, lookup.Rates.Source)
}

func TestPricingResolverBuildBlockKeepsReportedModelResolutions(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{
		{
			ModelPattern: "moonshot/kimi-k2.6",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("1"),
				Source:       PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "moonshot/kimi-k3",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("2"),
				Source:       PricingRowSourceFetched,
			},
		},
	})

	k26 := resolver.Lookup("moonshot/kimi-k2.6")
	k3 := resolver.Lookup("moonshot/kimi-k3")
	require.True(t, k26.OK)
	require.True(t, k3.OK)
	resolver.RecordResolvedComputed(
		"kimi-for-coding", "moonshot/kimi-k3", k3)
	resolver.RecordResolvedReported(
		"kimi-for-coding", "moonshot/kimi-k2.6", k26)

	block, err := resolver.BuildBlock()
	require.NoError(t, err)

	require.Contains(t, block.Models, "kimi-for-coding")
	provenance := block.Models["kimi-for-coding"]
	assert.Equal(t, CostSourceMixed, provenance.CostSource)
	require.Len(t, provenance.Resolutions, 2)
	assert.Equal(t, "moonshot/kimi-k2.6",
		provenance.Resolutions[0].PricedModel)
	assert.Equal(t, CostSourceReported,
		provenance.Resolutions[0].CostSource)
	assert.Equal(t, money.MustParseDollars("1"),
		provenance.Resolutions[0].InputCostPerMTok)
	assert.Equal(t, "moonshot/kimi-k3",
		provenance.Resolutions[1].PricedModel)
	assert.Equal(t, CostSourceComputed,
		provenance.Resolutions[1].CostSource)
	assert.Equal(t, money.MustParseDollars("2"),
		provenance.Resolutions[1].InputCostPerMTok)
	assert.NotContains(t, block.Models, "moonshot/kimi-k2.6")
	assert.NotContains(t, block.Models, "moonshot/kimi-k3")
}

func TestModelRatesCostForTokensTreatsReasoningAsOutputBreakdown(t *testing.T) {
	rates := ModelRates{
		InputPerMTok:  money.MustParseDollars("1"),
		OutputPerMTok: money.MustParseDollars("10"),
	}

	cost, err := rates.CostForTokens(1_000_000, 2_000_000, 500_000, 0, 0, 0)
	require.NoError(t, err)

	assert.Equal(t, money.MustParseDollars("21"), cost)
}

func TestModelRatesCostForTokensBillsReasoningOnlyRowsAsOutput(t *testing.T) {
	rates := ModelRates{
		OutputPerMTok: money.MustParseDollars("10"),
	}

	cost, err := rates.CostForTokens(0, 0, 500_000, 0, 0, 0)
	require.NoError(t, err)

	assert.Equal(t, money.MustParseDollars("5"), cost)
}

func TestModelRatesCostForTokensReturnsOverflow(t *testing.T) {
	rates := ModelRates{
		InputPerMTok: money.Money{Microdollars: math.MaxInt64},
	}

	_, err := rates.CostForTokens(2_000_000, 0, 0, 0, 0, 0)

	require.ErrorIs(t, err, money.ErrOverflow)
}

func TestModelRatesCostForTokensPricingBandBoundary(t *testing.T) {
	rates := ModelRates{
		InputPerMTok:      money.MustParseDollars("1"),
		OutputPerMTok:     money.MustParseDollars("2"),
		CacheWritePerMTok: money.MustParseDollars("0.50"),
		CacheReadPerMTok:  money.MustParseDollars("0.10"),
		Bands: []PricingBand{{
			AboveInputTokens:  200_000,
			InputPerMTok:      money.MustParseDollars("2"),
			OutputPerMTok:     money.MustParseDollars("3"),
			CacheWritePerMTok: money.MustParseDollars("1"),
			CacheReadPerMTok:  money.MustParseDollars("0.20"),
		}},
	}

	atBoundary, err := rates.CostForTokens(100_000, 10_000, 0, 50_000, 0, 50_000)
	require.NoError(t, err)
	aboveBoundary, err := rates.CostForTokens(100_001, 10_000, 0, 50_000, 0, 50_000)
	require.NoError(t, err)

	assert.Equal(t, money.Money{Microdollars: 150_000}, atBoundary)
	assert.Equal(t, money.Money{Microdollars: 290_002}, aboveBoundary)
}

func TestModelRatesRatesForTokensUsesHighestPricingBand(t *testing.T) {
	rates := ModelRates{
		InputPerMTok: money.MustParseDollars("1"),
		Bands: []PricingBand{
			{AboveInputTokens: 200_000, InputPerMTok: money.MustParseDollars("2")},
			{AboveInputTokens: 272_000, InputPerMTok: money.MustParseDollars("4")},
		},
	}

	selected := rates.RatesForTokens(272_001, 0, 0)

	assert.Equal(t, money.MustParseDollars("4"), selected.InputPerMTok)
}

func TestModelRatesPricesRequestsBeforeAggregation(t *testing.T) {
	rates := ModelRates{
		InputPerMTok: money.MustParseDollars("1"),
		Bands: []PricingBand{{
			AboveInputTokens: 200_000,
			InputPerMTok:     money.MustParseDollars("2"),
		}},
	}

	first, err := rates.CostForTokens(150_000, 0, 0, 0, 0, 0)
	require.NoError(t, err)
	second, err := rates.CostForTokens(150_000, 0, 0, 0, 0, 0)
	require.NoError(t, err)

	assert.Equal(t, money.Money{Microdollars: 300_000}, money.MustAdd(first, second))
}

func TestModelRatesCostForTokens1hCacheWrites(t *testing.T) {
	rates := ModelRates{
		InputPerMTok:        money.MustParseDollars("10"),
		OutputPerMTok:       money.MustParseDollars("50"),
		CacheWritePerMTok:   money.MustParseDollars("12.50"),
		CacheWrite1hPerMTok: money.MustParseDollars("20"),
		CacheReadPerMTok:    money.MustParseDollars("1"),
	}

	// Issue #1452's first sample request: every cache write is 1h TTL.
	cost, err := rates.CostForTokens(2, 62, 0, 8989, 8989, 15892)
	require.NoError(t, err)
	assert.Equal(t, money.Money{Microdollars: 198_792}, cost)

	// Mixed TTLs bill each portion at its own rate:
	// 150k x 12.50 + 100k x 20 = 1.875 + 2.0 dollars.
	mixed, err := rates.CostForTokens(0, 0, 0, 250_000, 100_000, 0)
	require.NoError(t, err)
	assert.Equal(t, money.MustParseDollars("3.875"), mixed)
}

func TestModelRatesCostForTokens1hFallsBackToBaseWriteRate(t *testing.T) {
	rates := ModelRates{
		CacheWritePerMTok: money.MustParseDollars("12.50"),
	}

	cost, err := rates.CostForTokens(0, 0, 0, 1_000_000, 1_000_000, 0)
	require.NoError(t, err)

	assert.Equal(t, money.MustParseDollars("12.50"), cost,
		"a model without a 1h rate bills 1h writes at the base write rate")
}

func TestModelRatesCostForTokensClamps1hToWriteTotal(t *testing.T) {
	rates := ModelRates{
		CacheWritePerMTok:   money.MustParseDollars("1"),
		CacheWrite1hPerMTok: money.MustParseDollars("2"),
	}

	cost, err := rates.CostForTokens(0, 0, 0, 250_000, 300_000, 0)
	require.NoError(t, err)

	assert.Equal(t, money.MustParseDollars("0.50"), cost,
		"the 1h subset never exceeds the flat write total")
}

func TestModelRatesRatesForTokensCopies1hRateFromBand(t *testing.T) {
	rates := ModelRates{
		CacheWrite1hPerMTok: money.MustParseDollars("1"),
		Bands: []PricingBand{{
			AboveInputTokens:    200_000,
			CacheWrite1hPerMTok: money.MustParseDollars("2"),
		}},
	}

	selected := rates.RatesForTokens(272_001, 0, 0)

	assert.Equal(t, money.MustParseDollars("2"), selected.CacheWrite1hPerMTok)
}

func TestModelRatesCostForTokensScopedAggregateUsesBaseRate(t *testing.T) {
	rates := ModelRates{
		InputPerMTok: money.MustParseDollars("1"),
		Bands: []PricingBand{{
			AboveInputTokens: 200_000,
			InputPerMTok:     money.MustParseDollars("2"),
		}},
	}

	cost, err := rates.CostForTokensScoped(false, 300_000, 0, 0, 0, 0, 0)
	require.NoError(t, err)

	assert.Equal(t, money.Money{Microdollars: 300_000}, cost)
}

func TestPricingResolverRecordResolvedCountsMatchesIndividualRecords(t *testing.T) {
	rows := []EffectivePricingRow{{
		ModelPattern: "priced-model",
		Rates: ModelRates{
			InputPerMTok: money.MustParseDollars("1"),
			Source:       PricingRowSourceFetched,
			Bands:        []PricingBand{{AboveInputTokens: 200_000, InputPerMTok: money.MustParseDollars("2")}},
		},
	}}
	for _, model := range []string{"priced-model", "unknown-model"} {
		t.Run(model, func(t *testing.T) {
			individual := NewPricingResolver(rows)
			counts := NewPricingResolver(rows)
			lookup := individual.Lookup(model)
			for range 2 {
				individual.RecordResolvedReported("reported-model", model, lookup)
				individual.RecordResolvedComputedRequest("reported-model", model, lookup, 100, 0, 0)
			}
			for range 3 {
				individual.RecordResolvedComputedRequest("reported-model", model, lookup, 200_001, 0, 0)
			}
			for range 4 {
				individual.RecordResolvedComputedAggregate("reported-model", model, lookup)
			}
			counts.RecordResolvedCounts("reported-model", model, lookup, 2, 2, 4, nil)
			counts.RecordResolvedCounts("reported-model", model, lookup, 0, 3, 0, new(200_000))
			counts.RecordResolvedCounts("unused-model", model, lookup, 0, 0, 0, nil)
			want, err := individual.BuildBlock()
			require.NoError(t, err)
			got, err := counts.BuildBlock()
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestPricingResolverBuildBlockPricingBandsAndApplicationCounts(t *testing.T) {
	baseUpdatedAt := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	bandUpdatedAt := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	resolver := NewPricingResolver([]EffectivePricingRow{{
		ModelPattern: "banded-model",
		Rates: ModelRates{
			InputPerMTok: money.MustParseDollars("1"),
			UpdatedAt:    &baseUpdatedAt,
			Source:       PricingRowSourceFetched,
			Bands: []PricingBand{{
				AboveInputTokens: 200_000,
				InputPerMTok:     money.MustParseDollars("2"),
				UpdatedAt:        &bandUpdatedAt,
			}},
		},
	}})
	lookup := resolver.Lookup("banded-model")
	require.True(t, lookup.OK)

	resolver.RecordComputedRequest("banded-model", lookup, 150_000, 0, 0)
	resolver.RecordComputedRequest("banded-model", lookup, 200_001, 0, 0)
	resolver.RecordComputedAggregate("banded-model", lookup)
	resolver.RecordReported("banded-model", lookup)
	block, err := resolver.BuildBlock()
	require.NoError(t, err)

	require.NotNil(t, block.LatestRowUpdatedAt)
	assert.Equal(t, bandUpdatedAt, *block.LatestRowUpdatedAt)
	model := onlyPricingResolution(t, block.Models["banded-model"])
	assert.Equal(t, []PricingBand{{
		AboveInputTokens: 200_000,
		InputPerMTok:     money.MustParseDollars("2"),
		UpdatedAt:        &bandUpdatedAt,
	}}, model.Bands)
	assert.Equal(t, PricingApplication{
		BaseRequestCount:  1,
		AggregateRowCount: 1,
		Bands: []AppliedPricingBand{{
			AboveInputTokens: 200_000,
			RequestCount:     1,
		}},
	}, model.Application)
}

func TestPricingResolverBuildBlockKeepsDistinct1hCacheWriteRates(t *testing.T) {
	t.Run("base rates", func(t *testing.T) {
		resolver := NewPricingResolver(nil)
		for _, rate := range []string{"6", "8"} {
			resolver.RecordComputedRequest("claude-test", PricingLookup{
				Pattern: "claude-test",
				OK:      true,
				Rates: ModelRates{
					CacheWritePerMTok:   money.MustParseDollars("3.75"),
					CacheWrite1hPerMTok: money.MustParseDollars(rate),
					Source:              PricingRowSourceFetched,
				},
			}, 100, 0, 0)
		}

		block, err := resolver.BuildBlock()
		require.NoError(t, err)
		resolutions := block.Models["claude-test"].Resolutions
		require.Len(t, resolutions, 2)
		assert.ElementsMatch(t, []money.Money{
			money.MustParseDollars("6"),
			money.MustParseDollars("8"),
		}, []money.Money{
			resolutions[0].CacheWrite1hCostPerMTok,
			resolutions[1].CacheWrite1hCostPerMTok,
		})
		for _, resolution := range resolutions {
			assert.Equal(t, 1, resolution.Application.BaseRequestCount)
		}
	})

	t.Run("band rates", func(t *testing.T) {
		resolver := NewPricingResolver(nil)
		for _, rate := range []string{"12", "16"} {
			resolver.RecordComputedRequest("claude-test", PricingLookup{
				Pattern: "claude-test",
				OK:      true,
				Rates: ModelRates{
					CacheWritePerMTok:   money.MustParseDollars("3.75"),
					CacheWrite1hPerMTok: money.MustParseDollars("6"),
					Source:              PricingRowSourceFetched,
					Bands: []PricingBand{{
						AboveInputTokens:    200_000,
						CacheWritePerMTok:   money.MustParseDollars("7.50"),
						CacheWrite1hPerMTok: money.MustParseDollars(rate),
					}},
				},
			}, 200_001, 0, 0)
		}

		block, err := resolver.BuildBlock()
		require.NoError(t, err)
		resolutions := block.Models["claude-test"].Resolutions
		require.Len(t, resolutions, 2)
		gotRates := make([]money.Money, 0, len(resolutions))
		for _, resolution := range resolutions {
			require.Len(t, resolution.Bands, 1)
			gotRates = append(
				gotRates, resolution.Bands[0].CacheWrite1hPerMTok)
		}
		assert.ElementsMatch(t, []money.Money{
			money.MustParseDollars("12"),
			money.MustParseDollars("16"),
		}, gotRates)
		for _, resolution := range resolutions {
			assert.Equal(t, []AppliedPricingBand{{
				AboveInputTokens: 200_000,
				RequestCount:     1,
			}}, resolution.Application.Bands)
		}
	})
}

func TestPricingResolverReportedOnlyRowDoesNotCountPricingApplication(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{{
		ModelPattern: "reported-model",
		Rates: ModelRates{
			InputPerMTok: money.MustParseDollars("1"),
			Bands: []PricingBand{{
				AboveInputTokens: 200_000,
				InputPerMTok:     money.MustParseDollars("2"),
			}},
		},
	}})
	lookup := resolver.Lookup("reported-model")
	resolver.RecordReported("reported-model", lookup)

	block, err := resolver.BuildBlock()
	require.NoError(t, err)

	model := onlyPricingResolution(t, block.Models["reported-model"])
	assert.Equal(t, PricingApplication{}, model.Application)
}

func TestPricingResolverUnresolvedRequestPreservesComputedProvenanceWithoutApplication(t *testing.T) {
	resolver := NewPricingResolver(nil)
	lookup := resolver.Lookup("unpriced-request-model")
	require.False(t, lookup.OK)

	resolver.RecordComputedRequest("unpriced-request-model", lookup, 150_000, 0, 0)
	block, err := resolver.BuildBlock()
	require.NoError(t, err)

	model := onlyPricingResolution(t, block.Models["unpriced-request-model"])
	assert.Equal(t, CostSourceComputed, model.CostSource)
	assert.Nil(t, model.MatchedPattern)
	assert.Equal(t, PricingApplication{}, model.Application)
}

func TestPricingResolverUnresolvedAggregatePreservesComputedProvenanceWithoutApplication(t *testing.T) {
	resolver := NewPricingResolver(nil)
	lookup := resolver.Lookup("unpriced-aggregate-model")
	require.False(t, lookup.OK)

	resolver.RecordComputedAggregate("unpriced-aggregate-model", lookup)
	block, err := resolver.BuildBlock()
	require.NoError(t, err)

	model := onlyPricingResolution(t, block.Models["unpriced-aggregate-model"])
	assert.Equal(t, CostSourceComputed, model.CostSource)
	assert.Nil(t, model.MatchedPattern)
	assert.Equal(t, PricingApplication{}, model.Application)
}

func TestPricingResolverBuildBlockModelsAndFallback(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{
		{
			ModelPattern: "claude-test",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"),
				CacheWritePerMTok: money.MustParseDollars("3.75"), CacheReadPerMTok: money.MustParseDollars("0.30"),
				Source: PricingRowSourceEmbedded,
			},
		},
		{
			ModelPattern: "unused-model",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("100"), OutputPerMTok: money.MustParseDollars("200"),
				Source: PricingRowSourceCustom,
			},
		},
	})

	claudeLookup := resolver.Lookup("claude-test")
	require.True(t, claudeLookup.OK)
	resolver.RecordComputed("claude-test", claudeLookup)
	unknownLookup := resolver.Lookup("unpriced-model")
	require.False(t, unknownLookup.OK)
	resolver.RecordComputed("unpriced-model", unknownLookup)

	block, err := resolver.BuildBlock()
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"claude-test", "unpriced-model"}, mapKeys(block.Models))
	assert.True(t, block.Fallback.Used)
	assert.Equal(t, []string{"claude-test"}, block.Fallback.Models)
	assert.NotContains(t, block.Fallback.Models, "unpriced-model")
	assert.NotContains(t, block.Models, "unused-model")

	unpriced := onlyPricingResolution(
		t, block.Models["unpriced-model"])
	assert.Nil(t, unpriced.MatchedPattern)
	assert.Zero(t, unpriced.InputCostPerMTok)
	assert.Zero(t, unpriced.OutputCostPerMTok)
	assert.Zero(t, unpriced.CacheWriteCostPerMTok)
	assert.Zero(t, unpriced.CacheReadCostPerMTok)
}

func TestPricingResolverReportedCostWithoutMatchingRateIsExplicit(t *testing.T) {
	resolver := NewPricingResolver(nil)
	lookup := resolver.Lookup("provider-opaque-model")
	require.False(t, lookup.OK)
	resolver.RecordReported("provider-opaque-model", lookup)

	block, err := resolver.BuildBlock()
	require.NoError(t, err)
	require.Contains(t, block.Models, "provider-opaque-model")
	provenance := block.Models["provider-opaque-model"]
	assert.Equal(t, CostSourceReported, provenance.CostSource)
	model := onlyPricingResolution(t, provenance)
	assert.Equal(t, CostSourceReported, model.CostSource)
	assert.Nil(t, model.MatchedPattern)
	assert.Zero(t, model.InputCostPerMTok)
	assert.Zero(t, model.OutputCostPerMTok)
	assert.Zero(t, model.CacheWriteCostPerMTok)
	assert.Zero(t, model.CacheReadCostPerMTok)
}

func TestPricingResolverCostSource(t *testing.T) {
	tests := []struct {
		name string
		acts func(*PricingResolver, PricingLookup)
		want CostSource
	}{
		{
			name: "computed",
			acts: func(r *PricingResolver, l PricingLookup) {
				r.RecordComputed("claude-test", l)
			},
			want: CostSourceComputed,
		},
		{
			name: "reported",
			acts: func(r *PricingResolver, l PricingLookup) {
				r.RecordReported("claude-test", l)
			},
			want: CostSourceReported,
		},
		{
			name: "mixed",
			acts: func(r *PricingResolver, l PricingLookup) {
				r.RecordComputed("claude-test", l)
				r.RecordReported("claude-test", l)
			},
			want: CostSourceMixed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver := NewPricingResolver([]EffectivePricingRow{{
				ModelPattern: "claude-test",
				Rates: ModelRates{
					InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"),
					Source: PricingRowSourceCustom,
				},
			}})
			lookup := resolver.Lookup("claude-test")
			require.True(t, lookup.OK)

			tt.acts(resolver, lookup)
			block, err := resolver.BuildBlock()
			require.NoError(t, err)

			assert.Equal(t, tt.want, block.CostSource)
			assert.Equal(t, tt.want, block.Models["claude-test"].CostSource)
		})
	}
}

func TestPricingResolverCostSourceDefaultsComputedWithoutModels(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{{
		ModelPattern: "claude-test",
		Rates: ModelRates{
			InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"),
			Source: PricingRowSourceCustom,
		},
	}})

	block, err := resolver.BuildBlock()
	require.NoError(t, err)

	assert.Equal(t, CostSourceComputed, block.CostSource)
	assert.Empty(t, block.Models)
}

func TestAllocateCostByWeightReconcilesToReportedTotal(t *testing.T) {
	total := money.Money{Microdollars: 30_000}
	allocated := AllocateCostByWeight(total, []money.Money{
		{Microdollars: 10},
		{Microdollars: 20},
	})

	require.Len(t, allocated, 2)
	assert.Equal(t, money.Money{Microdollars: 10_000}, allocated[0])
	assert.Equal(t, money.Money{Microdollars: 20_000}, allocated[1])
	assert.Equal(t, total, money.MustAdd(allocated[0], allocated[1]))
}

func TestPricingResolverLookupCachesByReportedModel(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{{
		ModelPattern: "claude-test",
		Rates: ModelRates{
			InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"),
			Source: PricingRowSourceCustom,
		},
	}})

	first := resolver.Lookup("claude-test-20260703")
	require.True(t, first.OK)
	require.Equal(t, "claude-test", first.Pattern)
	require.Len(t, resolver.lookupCache, 1)

	second := resolver.Lookup("claude-test-20260703")

	assert.Equal(t, first, second)
	assert.Len(t, resolver.lookupCache, 1)
}

func TestPricingResolverDeepClonesPricingBands(t *testing.T) {
	rows := []EffectivePricingRow{{
		ModelPattern: "banded-model",
		Rates: ModelRates{Bands: []PricingBand{{
			AboveInputTokens: 200_000,
			InputPerMTok:     money.MustParseDollars("2"),
		}}},
	}}
	resolver := NewPricingResolver(rows)
	rows[0].Rates.Bands[0].InputPerMTok = money.MustParseDollars("99")

	lookup := resolver.Lookup("banded-model")
	require.True(t, lookup.OK)
	lookup.Rates.Bands[0].InputPerMTok = money.MustParseDollars("88")
	second := resolver.Lookup("banded-model")

	assert.Equal(t, money.MustParseDollars("2"), second.Rates.Bands[0].InputPerMTok)
}

func TestPricingResolverSourceCanonicalOrder(t *testing.T) {
	tests := []struct {
		name string
		rows []EffectivePricingRow
		want string
	}{
		{
			name: "custom fetched",
			rows: []EffectivePricingRow{
				rowWithSource("custom", PricingRowSourceCustom),
				rowWithSource("fetched", PricingRowSourceFetched),
			},
			want: "custom+fetched",
		},
		{
			name: "custom embedded",
			rows: []EffectivePricingRow{
				rowWithSource("embedded", PricingRowSourceEmbedded),
				rowWithSource("custom", PricingRowSourceCustom),
			},
			want: "custom+embedded",
		},
		{
			name: "custom",
			rows: []EffectivePricingRow{rowWithSource("custom", PricingRowSourceCustom)},
			want: "custom",
		},
		{
			name: "fetched",
			rows: []EffectivePricingRow{rowWithSource("fetched", PricingRowSourceFetched)},
			want: "fetched",
		},
		{
			name: "fetched wins base source over embedded",
			rows: []EffectivePricingRow{
				rowWithSource("embedded", PricingRowSourceEmbedded),
				rowWithSource("fetched", PricingRowSourceFetched),
			},
			want: "fetched",
		},
		{
			name: "embedded",
			rows: []EffectivePricingRow{rowWithSource("embedded", PricingRowSourceEmbedded)},
			want: "embedded",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block, err := NewPricingResolver(tt.rows).BuildBlock()
			require.NoError(t, err)
			assert.Equal(t, tt.want, block.Source)
		})
	}
}

func TestPricingResolverTableVersionFollowsBaseSource(t *testing.T) {
	updatedAt := time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		rows []EffectivePricingRow
		want string
	}{
		{
			name: "fetched uses latest row timestamp",
			rows: []EffectivePricingRow{{
				ModelPattern: "fetched",
				Rates: ModelRates{
					InputPerMTok: money.MustParseDollars("1"), Source: PricingRowSourceFetched,
					UpdatedAt: &updatedAt,
				},
			}},
			want: "2026-07-03T12:00:00Z",
		},
		{
			name: "custom fetched uses fetched timestamp",
			rows: []EffectivePricingRow{
				{
					ModelPattern: "custom",
					Rates: ModelRates{
						InputPerMTok: money.MustParseDollars("1"), Source: PricingRowSourceCustom,
					},
				},
				{
					ModelPattern: "fetched",
					Rates: ModelRates{
						InputPerMTok: money.MustParseDollars("1"), Source: PricingRowSourceFetched,
						UpdatedAt: &updatedAt,
					},
				},
			},
			want: "2026-07-03T12:00:00Z",
		},
		{
			name: "custom only",
			rows: []EffectivePricingRow{{
				ModelPattern: "custom",
				Rates: ModelRates{
					InputPerMTok: money.MustParseDollars("1"), Source: PricingRowSourceCustom,
				},
			}},
			want: "custom",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block, err := NewPricingResolver(tt.rows).BuildBlock()
			require.NoError(t, err)
			assert.Equal(t, tt.want, block.TableVersion)
		})
	}
}

func TestPricingResolverJSONNesting(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{{
		ModelPattern: "claude-test",
		Rates: ModelRates{
			InputPerMTok: money.MustParseDollars("3"), OutputPerMTok: money.MustParseDollars("15"),
			Source: PricingRowSourceCustom,
		},
	}})
	lookup := resolver.Lookup("claude-test")
	require.True(t, lookup.OK)
	resolver.RecordComputed("claude-test", lookup)
	block, err := resolver.BuildBlock()
	require.NoError(t, err)

	got, err := json.Marshal(struct {
		Pricing PricingBlock `json:"pricing"`
	}{Pricing: block})
	require.NoError(t, err)

	assert.Contains(t, string(got), `"pricing":{"source":`)
	assert.Contains(t, string(got), `"models":{"claude-test":`)
	assert.NotContains(t, string(got), `"effective_model_rates"`)
}

func rowWithSource(pattern string, source PricingRowSource) EffectivePricingRow {
	return EffectivePricingRow{
		ModelPattern: pattern,
		Rates: ModelRates{
			InputPerMTok: money.MustParseDollars("1"), OutputPerMTok: money.MustParseDollars("2"),
			Source: source,
		},
	}
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func onlyPricingResolution(
	t *testing.T, provenance ModelPricingProvenance,
) EffectiveModelRate {
	t.Helper()
	require.Len(t, provenance.Resolutions, 1)
	return provenance.Resolutions[0]
}

func TestPricingResolverPricesOllamaCloudTagAtBaseModelRate(t *testing.T) {
	flat := []EffectivePricingRow{
		{
			ModelPattern: "kimi-k2.7-code",
			Rates: ModelRates{
				InputPerMTok:  money.MustParseDollars("0.95"),
				OutputPerMTok: money.MustParseDollars("4"),
				Source:        PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "gpt-oss:120b",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("5"),
				Source:       PricingRowSourceFetched,
			},
		},
		{
			// A nonzero catalogued Ollama cloud row keeps its own rate.
			ModelPattern: "ollama/gpt-oss:120b-cloud",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("2"),
				Source:       PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "qwen3.8",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("1"),
				Source:       PricingRowSourceFetched,
			},
		},
	}
	resolver := NewPricingResolver(flat)

	cases := []struct {
		name        string
		model       string
		wantOK      bool
		wantPattern string
		wantInput   money.Money
	}{
		{
			name:        "cloud tag strips to the base catalog row",
			model:       "kimi-k2.7-code:cloud",
			wantOK:      true,
			wantPattern: "kimi-k2.7-code",
			wantInput:   money.MustParseDollars("0.95"),
		},
		{
			name:        "nonzero catalogued cloud row matches before stripping",
			model:       "gpt-oss:120b-cloud",
			wantOK:      true,
			wantPattern: "ollama/gpt-oss:120b-cloud",
			wantInput:   money.MustParseDollars("2"),
		},
		{
			name:   "local size tag is not reduced to a hosted rate",
			model:  "qwen3.8:27b-mlx",
			wantOK: false,
		},
		{
			name:   "cloud tag on an unknown base stays unpriced",
			model:  "unknown-model:cloud",
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pricedModel, lookup := resolver.Resolve(tc.model, tc.model)
			assert.Equal(t, tc.model, pricedModel,
				"the reported name stays the priced model")
			require.Equal(t, tc.wantOK, lookup.OK)
			if !tc.wantOK {
				return
			}
			assert.Equal(t, tc.wantPattern, lookup.Pattern)
			assert.Equal(t, tc.wantInput, lookup.Rates.InputPerMTok)
		})
	}
}

func TestPricingResolverCustomCloudTagRateBeatsBaseFallback(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{
		{
			ModelPattern: "kimi-k2.7-code",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("0.95"),
				Source:       PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "kimi-k2.7-code:cloud",
			Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("7"),
				Source:       PricingRowSourceCustom,
			},
		},
	})

	pricedModel, lookup := resolver.Resolve(
		"kimi-k2.7-code:cloud", "kimi-k2.7-code:cloud")

	assert.Equal(t, "kimi-k2.7-code:cloud", pricedModel)
	require.True(t, lookup.OK)
	assert.Equal(t, "kimi-k2.7-code:cloud", lookup.Pattern)
	assert.Equal(t, money.MustParseDollars("7"), lookup.Rates.InputPerMTok)
}

func TestPricingResolverUsesGenAIBaseForOllamaCloudTag(t *testing.T) {
	genAI, err := pricingpkg.ParseGenAIPrices([]byte(`[
		{
			"id": "genai-only",
			"name": "GenAI Only",
			"api_pattern": "https://example.invalid",
			"model_match": {"starts_with": "only-model"},
			"models": [{
				"id": "only-model",
				"match": {"equals": "only-model"},
				"prices": {"input_mtok": 2, "output_mtok": 8}
			}]
		}
	]`))
	require.NoError(t, err)
	resolver := NewPricingResolver([]EffectivePricingRow{{
		GenAI: genAI, GenAISource: PricingRowSourceEmbedded,
	}})

	pricedModel, lookup := resolver.ResolveAt(
		"only-model:cloud", "only-model:cloud",
		time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC),
	)

	assert.Equal(t, "only-model:cloud", pricedModel)
	require.True(t, lookup.OK)
	assert.Equal(t, "genai-only/only-model", lookup.Pattern)
	assert.Equal(t, money.MustParseDollars("2"), lookup.Rates.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("8"), lookup.Rates.OutputPerMTok)
}

// LiteLLM publishes ollama/gpt-oss:120b-cloud with all-zero rates because
// Ollama Cloud simply bills the upstream model price. The resolver should
// treat that zero-rate cloud row as a placeholder and fall back to the real
// gpt-oss:120b rate.
func TestPricingResolverIgnoresZeroRateOllamaCloudRowAndFallsBackToBase(t *testing.T) {
	flat := []EffectivePricingRow{
		{
			ModelPattern: "gpt-oss:120b",
			Rates: ModelRates{
				InputPerMTok:  money.MustParseDollars("5"),
				OutputPerMTok: money.MustParseDollars("15"),
				Source:        PricingRowSourceFetched,
			},
		},
		{
			// Real LiteLLM placeholder row: all-zero Ollama Cloud rate.
			ModelPattern: "ollama/gpt-oss:120b-cloud",
			Rates:        ModelRates{Source: PricingRowSourceFetched},
		},
	}
	resolver := NewPricingResolver(flat)

	pricedModel, lookup := resolver.Resolve("gpt-oss:120b-cloud", "gpt-oss:120b-cloud")

	assert.Equal(t, "gpt-oss:120b-cloud", pricedModel)
	require.True(t, lookup.OK)
	assert.Equal(t, "gpt-oss:120b", lookup.Pattern)
	assert.Equal(t, money.MustParseDollars("5"), lookup.Rates.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("15"), lookup.Rates.OutputPerMTok)
}

// When the only match is a zero-rate Ollama Cloud placeholder and no untagged
// base row exists, the usage must stay unpriced rather than count as
// successfully priced at zero.
func TestPricingResolverLeavesZeroRateOllamaCloudRowUnresolvedWithoutBase(t *testing.T) {
	flat := []EffectivePricingRow{
		{
			ModelPattern: "ollama/gpt-oss:120b-cloud",
			Rates:        ModelRates{Source: PricingRowSourceFetched},
		},
	}
	resolver := NewPricingResolver(flat)

	pricedModel, lookup := resolver.Resolve("gpt-oss:120b-cloud", "gpt-oss:120b-cloud")

	assert.Equal(t, "gpt-oss:120b-cloud", pricedModel)
	assert.False(t, lookup.OK)
	assert.Empty(t, lookup.Pattern)
}

// A user may deliberately price an Ollama Cloud tag at zero, for example to
// model a free allowance. That explicit custom zero rate must win over the
// nonzero base row instead of being mistaken for a LiteLLM placeholder.
func TestPricingResolverKeepsCustomZeroRateForOllamaCloudTag(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{
		{
			ModelPattern: "gpt-oss:120b",
			Rates: ModelRates{
				InputPerMTok:  money.MustParseDollars("5"),
				OutputPerMTok: money.MustParseDollars("15"),
				Source:        PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "gpt-oss:120b-cloud",
			Rates:        ModelRates{Source: PricingRowSourceCustom},
		},
	})

	pricedModel, lookup := resolver.Resolve("gpt-oss:120b-cloud", "gpt-oss:120b-cloud")

	assert.Equal(t, "gpt-oss:120b-cloud", pricedModel)
	require.True(t, lookup.OK)
	assert.Equal(t, "gpt-oss:120b-cloud", lookup.Pattern)
	assert.Equal(t, PricingRowSourceCustom, lookup.Rates.Source)
	assert.Equal(t, money.Money{}, lookup.Rates.InputPerMTok)
	assert.Equal(t, money.Money{}, lookup.Rates.OutputPerMTok)
}

// A cloud row whose flat rates are all zero but which carries pricing bands
// is a real rate, not a placeholder, and must not be swapped for the base row.
func TestPricingResolverKeepsBandedZeroFlatRateForOllamaCloudTag(t *testing.T) {
	resolver := NewPricingResolver([]EffectivePricingRow{
		{
			ModelPattern: "gpt-oss:120b",
			Rates: ModelRates{
				InputPerMTok:  money.MustParseDollars("5"),
				OutputPerMTok: money.MustParseDollars("15"),
				Source:        PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "ollama/gpt-oss:120b-cloud",
			Rates: ModelRates{
				Source: PricingRowSourceFetched,
				Bands: []PricingBand{{
					AboveInputTokens: 200000,
					InputPerMTok:     money.MustParseDollars("1"),
					OutputPerMTok:    money.MustParseDollars("3"),
				}},
			},
		},
	})

	pricedModel, lookup := resolver.Resolve("gpt-oss:120b-cloud", "gpt-oss:120b-cloud")

	assert.Equal(t, "gpt-oss:120b-cloud", pricedModel)
	require.True(t, lookup.OK)
	assert.Equal(t, "ollama/gpt-oss:120b-cloud", lookup.Pattern)
	assert.Equal(t, money.Money{}, lookup.Rates.InputPerMTok)
	require.Len(t, lookup.Rates.Bands, 1)
	assert.Equal(t, money.MustParseDollars("1"), lookup.Rates.Bands[0].InputPerMTok)
}

// OpenCode records the Ollama model tag verbatim, so a Kimi K2.7 Code turn
// served through Ollama Cloud arrives as kimi-k2.7-code:cloud. Ollama bills
// that model per token at the same rate Moonshot publishes, which is the
// embedded GenAI Prices row for the untagged name.
func TestPricingResolverPricesKimiK27CodeOllamaCloudFromEmbeddedCatalog(t *testing.T) {
	embedded := pricingpkg.EmbeddedGenAIDocument()
	resolver := NewPricingResolver([]EffectivePricingRow{{
		GenAI: embedded.Prices, GenAIVersion: embedded.Version,
		GenAISource: PricingRowSourceEmbedded,
	}})

	pricedModel, lookup := resolver.ResolveAt(
		"kimi-k2.7-code:cloud", "kimi-k2.7-code:cloud",
		time.Date(2026, 9, 10, 20, 13, 10, 0, time.UTC),
	)

	assert.Equal(t, "kimi-k2.7-code:cloud", pricedModel)
	require.True(t, lookup.OK)
	assert.Equal(t, "moonshotai/kimi-k2.7-code", lookup.Pattern)
	assert.Equal(t, money.MustParseDollars("0.95"), lookup.Rates.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("4"), lookup.Rates.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("0.19"), lookup.Rates.CacheReadPerMTok)
}

// TestPricingResolverDependencyFingerprint checks the fingerprint against the
// resolver itself: it must change exactly when some reachable lookup result
// changes, so a resolver rule the fingerprint misses fails here.
func TestPricingResolverDependencyFingerprint(t *testing.T) {
	observed := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	later := observed.Add(24 * time.Hour)
	genAIDocument := func(alphaLater, betaLater, gammaLater string) *pricingpkg.GenAIPrices {
		model := func(id, laterPrice string) string {
			return `{"id": "` + id + `", "match": {"equals": "` + id + `"},
				"prices": [
					{"prices": {"input_mtok": 1}},
					{"constraint": {"start_date": "2026-09-01"},
					 "prices": {"input_mtok": ` + laterPrice + `}}
				]}`
		}
		prices, err := pricingpkg.ParseGenAIPrices([]byte(`[{
			"id": "genai", "name": "GenAI", "api_pattern": "https://example.invalid",
			"model_match": {"starts_with": "genai-"},
			"models": [` + model("genai-alpha", alphaLater) + `,` +
			model("genai-beta", betaLater) + `,` + model("genai-gamma", gammaLater) + `]
		}]`))
		require.NoError(t, err)
		return prices
	}
	fetched := func(pattern, rate string) EffectivePricingRow {
		return EffectivePricingRow{ModelPattern: pattern, Rates: ModelRates{
			InputPerMTok: money.MustParseDollars(rate), Source: PricingRowSourceFetched,
		}}
	}
	custom := func(pattern, rate string) EffectivePricingRow {
		return EffectivePricingRow{ModelPattern: pattern, Rates: ModelRates{
			InputPerMTok: money.MustParseDollars(rate), Source: PricingRowSourceCustom,
		}}
	}
	const genAIIndex = 0
	baseRows := func() []EffectivePricingRow {
		return []EffectivePricingRow{
			{GenAI: genAIDocument("2", "2", "2"), GenAISource: PricingRowSourceEmbedded},
			{ModelPattern: "test/model-a", Rates: ModelRates{
				InputPerMTok: money.MustParseDollars("1"), UpdatedAt: &observed,
				Source: PricingRowSourceFetched,
				Bands: []PricingBand{{
					AboveInputTokens: 200_000,
					InputPerMTok:     money.MustParseDollars("2"),
					UpdatedAt:        &observed,
				}},
			}},
			fetched("other-model", "5"),
			fetched("kimi-x", "3"),
			fetched("kimi-y:cloud", "6"),
			fetched("kimi-y", "3"),
			fetched("gpt-5.6-luna", "0.2"),
			fetched("gpt-5.6-luna@priority", "0.4"),
			custom("genai-gamma", "7"),
		}
	}
	type input struct{ provider, reported, canonical string }
	inputs := map[string]input{
		"model-a":           {reported: "model-a", canonical: "model-a"},
		"alias-a":           {reported: "alias-a", canonical: "model-a"},
		"billed":            {provider: pricingpkg.PositAssistantProviderID, reported: "model-a", canonical: "model-a"},
		"tier":              {reported: "model-a-high", canonical: "model-a-high"},
		"unpriced":          {reported: "unpriced", canonical: "unpriced"},
		"kimi-x:cloud":      {reported: "kimi-x:cloud", canonical: "kimi-x:cloud"},
		"kimi-y:cloud":      {reported: "kimi-y:cloud", canonical: "kimi-y:cloud"},
		"genai-alpha":       {reported: "genai-alpha", canonical: "genai-alpha"},
		"genai-alpha:cloud": {reported: "genai-alpha:cloud", canonical: "genai-alpha:cloud"},
		"genai-gamma":       {reported: "genai-gamma", canonical: "genai-gamma"},
		"priority":          {provider: pricingpkg.OpenAIPriorityProviderID, reported: "gpt-5.6-luna", canonical: "gpt-5.6-luna"},
	}
	usesModelA := []string{"model-a", "alias-a", "billed", "tier"}

	fingerprint := func(rows []EffectivePricingRow, in input) string {
		value, err := NewPricingResolver(rows).DependencyFingerprint(
			in.provider, in.reported, in.canonical)
		require.NoError(t, err)
		return value
	}
	// resolutions is everything a priced fact can observe, minus UpdatedAt,
	// at a timestamp in each GenAI price period and with no timestamp.
	resolutions := func(rows []EffectivePricingRow, in input) []any {
		resolver := NewPricingResolver(rows)
		withoutUpdatedAt := func(lookup PricingLookup) PricingLookup {
			lookup.Rates.UpdatedAt = nil
			lookup.Rates.Bands = slices.Clone(lookup.Rates.Bands)
			for i := range lookup.Rates.Bands {
				lookup.Rates.Bands[i].UpdatedAt = nil
			}
			return lookup
		}
		var out []any
		for _, at := range []time.Time{
			{}, observed, time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC),
		} {
			priced, lookup := resolver.ResolveAt(in.reported, in.canonical, at)
			billedModel, billed, err := resolver.ResolveBilledAt(
				in.provider, in.reported, in.canonical, at)
			require.NoError(t, err)
			out = append(out, priced, withoutUpdatedAt(lookup),
				billedModel, withoutUpdatedAt(billed))
		}
		return out
	}

	tests := []struct {
		name   string
		mutate func([]EffectivePricingRow) []EffectivePricingRow
		want   []string // inputs whose fingerprint must change
	}{
		{"unrelated row rate", func(rows []EffectivePricingRow) []EffectivePricingRow {
			rows[2] = fetched("other-model", "9")
			return rows
		}, nil},
		{"updated_at only", func(rows []EffectivePricingRow) []EffectivePricingRow {
			rows[1].Rates.UpdatedAt = &later
			rows[1].Rates.Bands[0].UpdatedAt = &later
			return rows
		}, nil},
		{"used rate", func(rows []EffectivePricingRow) []EffectivePricingRow {
			rows[1].Rates.InputPerMTok = money.MustParseDollars("1.5")
			return rows
		}, usesModelA},
		{"used band", func(rows []EffectivePricingRow) []EffectivePricingRow {
			rows[1].Rates.Bands[0].InputPerMTok = money.MustParseDollars("2.5")
			return rows
		}, usesModelA},
		{"used row removed", func(rows []EffectivePricingRow) []EffectivePricingRow {
			return slices.Delete(rows, 1, 2)
		}, usesModelA},
		{"new exact row beats provider-qualified row", func(rows []EffectivePricingRow) []EffectivePricingRow {
			return append(rows, fetched("model-a", "4"))
		}, usesModelA},
		{"new tier row beats stripped base row", func(rows []EffectivePricingRow) []EffectivePricingRow {
			return append(rows, fetched("model-a-high", "4"))
		}, []string{"tier"}},
		{"unpriced model gains a row", func(rows []EffectivePricingRow) []EffectivePricingRow {
			return append(rows, fetched("unpriced", "1"))
		}, []string{"unpriced"}},
		{"custom override for reported alias", func(rows []EffectivePricingRow) []EffectivePricingRow {
			return append(rows, custom("alias-a", "1"))
		}, []string{"alias-a"}},
		{"ollama base row", func(rows []EffectivePricingRow) []EffectivePricingRow {
			rows[3] = fetched("kimi-x", "4")
			return rows
		}, []string{"kimi-x:cloud"}},
		{"base of a priced tagged row", func(rows []EffectivePricingRow) []EffectivePricingRow {
			rows[5] = fetched("kimi-y", "4")
			return rows
		}, nil},
		{"genai later period of a used model", func(rows []EffectivePricingRow) []EffectivePricingRow {
			rows[genAIIndex].GenAI = genAIDocument("3", "2", "2")
			return rows
		}, []string{"genai-alpha", "genai-alpha:cloud"}},
		{"genai later period of another model", func(rows []EffectivePricingRow) []EffectivePricingRow {
			rows[genAIIndex].GenAI = genAIDocument("2", "3", "2")
			return rows
		}, nil},
		{"genai price behind a custom rate", func(rows []EffectivePricingRow) []EffectivePricingRow {
			rows[genAIIndex].GenAI = genAIDocument("2", "2", "3")
			return rows
		}, nil},
		{"priority rate", func(rows []EffectivePricingRow) []EffectivePricingRow {
			index := slices.IndexFunc(rows, func(row EffectivePricingRow) bool {
				return row.ModelPattern == "gpt-5.6-luna@priority"
			})
			require.NotEqual(t, -1, index, "the priority row belongs to this fixture")
			rows[index].Rates.InputPerMTok = money.MustParseDollars("0.6")
			return rows
		}, []string{"priority"}},
		{"custom rate removed exposes genai", func(rows []EffectivePricingRow) []EffectivePricingRow {
			return rows[:len(rows)-1]
		}, []string{"genai-gamma"}},
	}
	t.Run("configured target eras and mappings", func(t *testing.T) {
		t.Cleanup(func() { pricingpkg.SetConfiguredAliases(nil) })
		in := input{reported: "gateway-kimi", canonical: "gateway-kimi"}
		rows := append(baseRows(), fetched(pricingpkg.KimiK26Canonical, "2"), fetched(pricingpkg.KimiK3Canonical, "3"))
		before := fingerprint(rows, in)
		pricingpkg.SetConfiguredAliases(map[string]string{"gateway-kimi": "kimi-for-coding"})
		mapped := fingerprint(rows, in)
		assert.NotEqual(t, before, mapped)
		repriced := slices.Clone(rows)
		repriced[len(repriced)-2] = fetched(pricingpkg.KimiK26Canonical, "4")
		assert.NotEqual(t, mapped, fingerprint(repriced, in))

		pricingpkg.SetConfiguredAliases(map[string]string{"gateway-kimi": "kimi-for-coding", "other": "model-a"})
		assert.Equal(t, mapped, fingerprint(rows, in))
		pricingpkg.SetConfiguredAliases(map[string]string{"gateway-kimi": "model-a"})
		assert.NotEqual(t, mapped, fingerprint(rows, in))
		pricingpkg.SetConfiguredAliases(nil)
		assert.Equal(t, before, fingerprint(rows, in))
	})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for name, in := range inputs {
				before, after := baseRows(), tt.mutate(baseRows())
				fingerprintChanged := fingerprint(before, in) != fingerprint(after, in)
				assert.Equal(t, slices.Contains(tt.want, name), fingerprintChanged,
					"fingerprint change for %s", name)
				assert.Equal(t,
					!reflect.DeepEqual(resolutions(before, in), resolutions(after, in)),
					fingerprintChanged,
					"fingerprint must change exactly when %s resolves differently", name)
			}
		})
	}
}

func TestPricingResolverResolvesGeminiDisplayNames(t *testing.T) {
	genAI, err := pricingpkg.ParseGenAIPrices([]byte(`[
		{
			"id": "google",
			"name": "Google",
			"api_pattern": "https://example.invalid",
			"model_match": {"contains": "gemini"},
			"provider_match": {"or": [{"contains": "google"}, {"contains": "gemini"}]},
			"models": [
				{
					"id": "gemini-4-neon",
					"match": {"or": [{"equals": "gemini-4-neon"}, {"starts_with": "gemini-4-neon-preview"}]},
					"prices": {"input_mtok": 3, "cache_read_mtok": 0.15, "output_mtok": 15}
				},
				{
					"id": "gemini-4-argon",
					"match": {"equals": "gemini-4-argon"},
					"prices": [
						{"prices": {"input_mtok": 2, "cache_read_mtok": 0.1, "output_mtok": 10}},
						{"constraint": {"start_date": "2026-12-01"}, "prices": {"input_mtok": 4, "cache_read_mtok": 0.2, "output_mtok": 20}}
					]
				},
				{
					"id": "gemini-3.5-flash",
					"match": {"equals": "gemini-3.5-flash"},
					"prices": {"input_mtok": 1.5, "cache_read_mtok": 0.15, "output_mtok": 6}
				}
			]
		}
	]`))
	require.NoError(t, err)

	flatRows := []EffectivePricingRow{
		{
			ModelPattern: "gemini/gemini-4-neon",
			Rates: ModelRates{
				InputPerMTok:     money.MustParseDollars("3"),
				OutputPerMTok:    money.MustParseDollars("15"),
				CacheReadPerMTok: money.MustParseDollars("0.15"),
				Source:           PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "vertex_ai/gemini-4-neon",
			Rates: ModelRates{
				InputPerMTok:     money.MustParseDollars("3"),
				OutputPerMTok:    money.MustParseDollars("15"),
				CacheReadPerMTok: money.MustParseDollars("0.15"),
				Source:           PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "github_copilot/gemini-4-neon",
			Rates: ModelRates{
				InputPerMTok:     money.MustParseDollars("3"),
				OutputPerMTok:    money.MustParseDollars("15"),
				CacheReadPerMTok: money.MustParseDollars("0.15"),
				Source:           PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "gemini/gemini-helium",
			Rates: ModelRates{
				InputPerMTok:     money.MustParseDollars("1.5"),
				OutputPerMTok:    money.MustParseDollars("7.5"),
				CacheReadPerMTok: money.MustParseDollars("0.075"),
				Source:           PricingRowSourceFetched,
			},
		},
		{
			ModelPattern: "vertex_ai/gemini-helium",
			Rates: ModelRates{
				InputPerMTok:     money.MustParseDollars("1.5"),
				OutputPerMTok:    money.MustParseDollars("7.5"),
				CacheReadPerMTok: money.MustParseDollars("0.075"),
				Source:           PricingRowSourceFetched,
			},
		},
	}

	resolver := NewPricingResolver(append(slices.Clone(flatRows), EffectivePricingRow{
		GenAI: genAI, GenAISource: PricingRowSourceFetched,
	}))

	nov := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	dec := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	t.Run("timestamped display names match GenAI Prices including date windows", func(t *testing.T) {
		tests := []struct {
			model       string
			at          time.Time
			wantPattern string
			wantInput   string
			wantOutput  string
			wantRead    string
		}{
			{"Gemini 4 Neon (High)", nov, "google/gemini-4-neon", "3", "15", "0.15"},
			{"Gemini 4 Neon", nov, "google/gemini-4-neon", "3", "15", "0.15"},
			{"Gemini Neon (High)", nov, "google/gemini-4-neon", "3", "15", "0.15"},
			{"gemini-neon", nov, "google/gemini-4-neon", "3", "15", "0.15"},
			{"Gemini 4 Argon (High)", nov, "google/gemini-4-argon", "2", "10", "0.1"},
			{"Gemini 4 Argon (High)", dec, "google/gemini-4-argon", "4", "20", "0.2"},
			{"Gemini Argon (High)", dec, "google/gemini-4-argon", "4", "20", "0.2"},
			{"gemini-argon", dec, "google/gemini-4-argon", "4", "20", "0.2"},
			{"Gemini 3.5 Flash (High)", nov, "google/gemini-3.5-flash", "1.5", "6", "0.15"},
			{"Gemini Helium (High)", dec, "gemini/gemini-helium", "1.5", "7.5", "0.075"},
			{"gemini-helium", dec, "gemini/gemini-helium", "1.5", "7.5", "0.075"},
		}
		for _, tt := range tests {
			priced, lookup := resolver.ResolveAt(tt.model, tt.model, tt.at)
			require.True(t, lookup.OK, "%s should resolve", tt.model)
			assert.Equal(t, tt.model, priced)
			assert.Equal(t, tt.wantPattern, lookup.Pattern)
			assert.Equal(t, money.MustParseDollars(tt.wantInput), lookup.Rates.InputPerMTok)
			assert.Equal(t, money.MustParseDollars(tt.wantOutput), lookup.Rates.OutputPerMTok)
			assert.Equal(t, money.MustParseDollars(tt.wantRead), lookup.Rates.CacheReadPerMTok)
		}
	})

	t.Run("untimestamped display name resolves via fixed Gemini 4 flat fallback", func(t *testing.T) {
		for _, model := range []string{"Gemini 4 Neon (High)", "gemini-4-neon", "Gemini Neon (High)", "gemini-neon"} {
			priced, lookup := resolver.ResolveAt(model, model, time.Time{})
			require.True(t, lookup.OK, "%s should resolve", model)
			assert.Equal(t, model, priced)
			assert.Equal(t, "gemini/gemini-4-neon", lookup.Pattern)
			assert.Equal(t, money.MustParseDollars("3"), lookup.Rates.InputPerMTok)
			assert.Equal(t, money.MustParseDollars("15"), lookup.Rates.OutputPerMTok)
			assert.Equal(t, money.MustParseDollars("0.15"), lookup.Rates.CacheReadPerMTok)
		}
		for _, model := range []string{"Gemini Helium (High)", "gemini-helium"} {
			priced, lookup := resolver.ResolveAt(model, model, time.Time{})
			require.True(t, lookup.OK, "%s should resolve", model)
			assert.Equal(t, model, priced)
			assert.Equal(t, "gemini/gemini-helium", lookup.Pattern)
			assert.Equal(t, money.MustParseDollars("1.5"), lookup.Rates.InputPerMTok)
			assert.Equal(t, money.MustParseDollars("7.5"), lookup.Rates.OutputPerMTok)
			assert.Equal(t, money.MustParseDollars("0.075"), lookup.Rates.CacheReadPerMTok)
		}
	})

	t.Run("dependency fingerprint tracks flat Gemini 4 target for uncanonicalized bare id", func(t *testing.T) {
		flatOnly := NewPricingResolver(flatRows)
		before, err := flatOnly.DependencyFingerprint("", "gemini-4-neon", "gemini-4-neon")
		require.NoError(t, err)
		repricedRows := slices.Clone(flatRows)
		repricedRows[0].Rates.InputPerMTok = money.MustParseDollars("4")
		after, err := NewPricingResolver(repricedRows).DependencyFingerprint("", "gemini-4-neon", "gemini-4-neon")
		require.NoError(t, err)
		assert.NotEqual(t, before, after)
	})

	t.Run("custom override wins over GenAI Prices for display name", func(t *testing.T) {
		customResolver := NewPricingResolver([]EffectivePricingRow{
			{
				ModelPattern: "Gemini 4 Neon (High)",
				Rates: ModelRates{
					InputPerMTok: money.MustParseDollars("9"),
					Source:       PricingRowSourceCustom,
				},
			},
			{GenAI: genAI, GenAISource: PricingRowSourceFetched},
		})
		priced, lookup := customResolver.ResolveAt("Gemini 4 Neon (High)", "Gemini 4 Neon (High)", nov)
		require.True(t, lookup.OK)
		assert.Equal(t, "Gemini 4 Neon (High)", priced)
		assert.Equal(t, PricingRowSourceCustom, lookup.Rates.Source)
		assert.Equal(t, money.MustParseDollars("9"), lookup.Rates.InputPerMTok)
	})

	t.Run("dependency fingerprint tracks GenAI rate changes for display names", func(t *testing.T) {
		updatedGenAI, parseErr := pricingpkg.ParseGenAIPrices([]byte(`[
			{
				"id": "google",
				"name": "Google",
				"api_pattern": "https://example.invalid",
				"model_match": {"contains": "gemini"},
				"models": [{
					"id": "gemini-4-neon",
					"match": {"equals": "gemini-4-neon"},
					"prices": {"input_mtok": 5, "cache_read_mtok": 0.25, "output_mtok": 25}
				}]
			}
		]`))
		require.NoError(t, parseErr)
		before, err := resolver.DependencyFingerprint("", "Gemini 4 Neon (High)", "Gemini 4 Neon (High)")
		require.NoError(t, err)
		afterResolver := NewPricingResolver(append(slices.Clone(flatRows), EffectivePricingRow{
			GenAI: updatedGenAI, GenAISource: PricingRowSourceFetched,
		}))
		after, err := afterResolver.DependencyFingerprint("", "Gemini 4 Neon (High)", "Gemini 4 Neon (High)")
		require.NoError(t, err)
		assert.NotEqual(t, before, after)
	})
}

func TestPricingResolverResolvesGemini31Pro(t *testing.T) {
	genAI, err := pricingpkg.ParseGenAIPrices([]byte(`[
		{
			"id": "google",
			"name": "Google",
			"api_pattern": "https://example.invalid",
			"model_match": {"contains": "gemini"},
			"provider_match": {"or": [{"contains": "google"}, {"contains": "gemini"}]},
			"models": [
				{
					"id": "gemini-3.1-pro-preview",
					"match": {"starts_with": "gemini-3.1-pro-preview"},
					"prices": {
						"input_mtok": {"base": 2, "tiers": [{"start": 200000, "price": 4}]},
						"cache_read_mtok": {"base": 0.2, "tiers": [{"start": 200000, "price": 0.4}]},
						"output_mtok": {"base": 12, "tiers": [{"start": 200000, "price": 18}]}
					}
				}
			]
		}
	]`))
	require.NoError(t, err)

	flatRows := []EffectivePricingRow{
		{
			ModelPattern: "gemini-3.1-pro-preview",
			Rates: ModelRates{
				InputPerMTok:     money.MustParseDollars("2"),
				OutputPerMTok:    money.MustParseDollars("12"),
				CacheReadPerMTok: money.MustParseDollars("0.2"),
				Source:           PricingRowSourceFetched,
				Bands: []PricingBand{{
					AboveInputTokens: 200_000,
					InputPerMTok:     money.MustParseDollars("4"),
					OutputPerMTok:    money.MustParseDollars("18"),
					CacheReadPerMTok: money.MustParseDollars("0.4"),
				}},
			},
		},
		{
			ModelPattern: "deepinfra/google/gemini-3.1-pro",
			Rates: ModelRates{
				InputPerMTok:  money.MustParseDollars("2"),
				OutputPerMTok: money.MustParseDollars("12"),
				Source:        PricingRowSourceFetched,
			},
		},
	}

	resolver := NewPricingResolver(append(slices.Clone(flatRows), EffectivePricingRow{
		GenAI: genAI, GenAISource: PricingRowSourceFetched,
	}))
	nov := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

	t.Run("timestamped bare id and display name match GenAI Prices with tiers", func(t *testing.T) {
		for _, model := range []string{"gemini-3.1-pro", "Gemini 3.1 Pro (High)"} {
			priced, lookup := resolver.ResolveAt(model, model, nov)
			require.True(t, lookup.OK, "%s should resolve", model)
			assert.Equal(t, model, priced)
			assert.Equal(t, "google/gemini-3.1-pro-preview", lookup.Pattern)
			assert.Equal(t, money.MustParseDollars("2"), lookup.Rates.InputPerMTok)
			assert.Equal(t, money.MustParseDollars("12"), lookup.Rates.OutputPerMTok)
			assert.Equal(t, money.MustParseDollars("0.2"), lookup.Rates.CacheReadPerMTok)
			require.Len(t, lookup.Rates.Bands, 1)
			assert.Equal(t, 200_000, lookup.Rates.Bands[0].AboveInputTokens)
			assert.Equal(t, money.MustParseDollars("4"), lookup.Rates.Bands[0].InputPerMTok)
			assert.Equal(t, money.MustParseDollars("18"), lookup.Rates.Bands[0].OutputPerMTok)
			assert.Equal(t, money.MustParseDollars("0.4"), lookup.Rates.Bands[0].CacheReadPerMTok)
		}
	})

	t.Run("flat fallback resolves to gemini-3.1-pro-preview instead of third-party suffix row", func(t *testing.T) {
		flatOnly := NewPricingResolver(flatRows)
		for _, model := range []string{"gemini-3.1-pro", "Gemini 3.1 Pro (High)"} {
			priced, lookup := flatOnly.ResolveAt(model, model, nov)
			require.True(t, lookup.OK, "%s should resolve", model)
			assert.Equal(t, model, priced)
			assert.Equal(t, "gemini-3.1-pro-preview", lookup.Pattern)
			assert.Equal(t, money.MustParseDollars("2"), lookup.Rates.InputPerMTok)
			assert.Equal(t, money.MustParseDollars("12"), lookup.Rates.OutputPerMTok)
			assert.Equal(t, money.MustParseDollars("0.2"), lookup.Rates.CacheReadPerMTok)
			require.Len(t, lookup.Rates.Bands, 1)
		}
		_, deepinfra := flatOnly.ResolveAt("deepinfra/google/gemini-3.1-pro", "deepinfra/google/gemini-3.1-pro", nov)
		require.True(t, deepinfra.OK)
		assert.Equal(t, "deepinfra/google/gemini-3.1-pro", deepinfra.Pattern)
		assert.Zero(t, deepinfra.Rates.CacheReadPerMTok.Microdollars)
	})

	t.Run("custom override wins for bare gemini-3.1-pro", func(t *testing.T) {
		customResolver := NewPricingResolver([]EffectivePricingRow{
			{
				ModelPattern: "gemini-3.1-pro",
				Rates: ModelRates{
					InputPerMTok: money.MustParseDollars("9"),
					Source:       PricingRowSourceCustom,
				},
			},
			flatRows[0],
			{GenAI: genAI, GenAISource: PricingRowSourceFetched},
		})
		_, lookup := customResolver.ResolveAt("gemini-3.1-pro", "gemini-3.1-pro", nov)
		require.True(t, lookup.OK)
		assert.Equal(t, PricingRowSourceCustom, lookup.Rates.Source)
		assert.Equal(t, money.MustParseDollars("9"), lookup.Rates.InputPerMTok)
	})

	t.Run("dependency fingerprint tracks preview rate changes for uncanonicalized gemini-3.1-pro", func(t *testing.T) {
		updatedGenAI, parseErr := pricingpkg.ParseGenAIPrices([]byte(`[
			{
				"id": "google",
				"name": "Google",
				"api_pattern": "https://example.invalid",
				"model_match": {"contains": "gemini"},
				"models": [{
					"id": "gemini-3.1-pro-preview",
					"match": {"starts_with": "gemini-3.1-pro-preview"},
					"prices": {"input_mtok": 3, "cache_read_mtok": 0.3, "output_mtok": 15}
				}]
			}
		]`))
		require.NoError(t, parseErr)
		before, err := resolver.DependencyFingerprint("", "gemini-3.1-pro", "gemini-3.1-pro")
		require.NoError(t, err)
		afterResolver := NewPricingResolver(append(slices.Clone(flatRows), EffectivePricingRow{
			GenAI: updatedGenAI, GenAISource: PricingRowSourceFetched,
		}))
		after, err := afterResolver.DependencyFingerprint("", "gemini-3.1-pro", "gemini-3.1-pro")
		require.NoError(t, err)
		assert.NotEqual(t, before, after)

		flatBefore, err := NewPricingResolver(flatRows).DependencyFingerprint("", "gemini-3.1-pro", "gemini-3.1-pro")
		require.NoError(t, err)
		repricedFlat := slices.Clone(flatRows)
		repricedFlat[0].Rates.InputPerMTok = money.MustParseDollars("3")
		flatAfter, err := NewPricingResolver(repricedFlat).DependencyFingerprint("", "gemini-3.1-pro", "gemini-3.1-pro")
		require.NoError(t, err)
		assert.NotEqual(t, flatBefore, flatAfter)
	})
}
