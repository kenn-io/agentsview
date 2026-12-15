package catalog

import (
	"encoding/json/jsontext"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
)

func TestParseGenAIRateRejectsNegativePrices(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "scalar", raw: `-0.0000004`},
		{name: "tier base", raw: `{"base": -0.0000004, "tiers": []}`},
		{
			name: "tier price",
			raw:  `{"base": 0, "tiers": [{"start": 0, "price": -0.0000004}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseGenAIRate(jsontext.Value(tt.raw))
			assert.ErrorContains(t, err, "must be non-negative")
		})
	}
}

func TestParseGenAIRateAcceptsZeroPrices(t *testing.T) {
	for _, raw := range []string{
		`0`,
		`{"base": 0, "tiers": [{"start": 0, "price": 0}]}`,
	} {
		_, err := parseGenAIRate(jsontext.Value(raw))
		assert.NoError(t, err)
	}
}

func TestParseGenAIPricesResolvesMatchingConditionsAndTiers(t *testing.T) {
	data := []byte(`[
		{
			"id": "openai",
			"name": "OpenAI",
			"api_pattern": "https://example.invalid",
			"model_match": {"starts_with": "gpt-"},
			"provider_match": {"contains": "openai"},
			"models": [{
				"id": "gpt-5.6-luna",
				"match": {"or": [
					{"equals": "gpt-5.6-luna"},
					{"regex": "^gpt-5\\.6-luna-\\d{4}-\\d{2}-\\d{2}$"}
				]},
				"prices": [
					{"prices": {
						"input_mtok": {"base": 1, "tiers": [{"start": 272000, "price": 2}]},
						"output_mtok": 6,
						"cache_write_mtok": 1.25,
						"cache_write_1h_mtok": 2,
						"cache_read_mtok": 0.1,
						"input_audio_mtok": 99
					}},
					{"constraint": {"start_date": "2026-07-30"}, "prices": {
						"input_mtok": {"base": 0.2, "tiers": [{"start": 272000, "price": 0.4}]},
						"output_mtok": {"base": 1.2, "tiers": [{"start": 272000, "price": 1.8}]},
						"cache_write_mtok": 0.25,
						"cache_write_1h_mtok": {"base": 0.4, "tiers": [{"start": 272000, "price": 0.8}]},
						"cache_read_mtok": 0.02
					}}
				]
			}]
		},
		{
			"id": "azure",
			"name": "Azure",
			"api_pattern": "https://example.invalid",
			"provider_match": {"and": [
				{"starts_with": "azure"},
				{"ends_with": "gateway"}
			]},
			"fallback_model_providers": ["openai"],
			"models": []
		}
	]`)

	prices, err := ParseGenAIPrices(data)
	require.NoError(t, err)
	assert.Equal(t, data, prices.RawJSON(), "the persisted document stays upstream JSON")
	assert.NotEmpty(t, prices.Version())

	before, ok := prices.Resolve(
		"openai-compatible", "gpt-5.6-luna-2026-07-13",
		time.Date(2026, 7, 29, 16, 59, 59, 0, time.FixedZone("west", -7*60*60)),
	)
	require.True(t, ok)
	assert.Equal(t, money.MustParseDollars("1"), before.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("6"), before.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("2"), before.CacheCreation1hPerMTok)
	require.Len(t, before.Bands, 1)
	assert.Equal(t, 272000, before.Bands[0].AboveInputTokens)
	assert.Equal(t, money.MustParseDollars("2"), before.Bands[0].InputPerMTok)
	assert.Equal(t, money.MustParseDollars("6"), before.Bands[0].OutputPerMTok)

	after, ok := prices.Resolve(
		"azure-private-gateway", "gpt-5.6-luna",
		time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC),
	)
	require.True(t, ok, "Azure finds the OpenAI model through its fallback provider")
	assert.Equal(t, money.MustParseDollars("0.2"), after.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("1.2"), after.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("0.4"), after.CacheCreation1hPerMTok)
	require.Len(t, after.Bands, 1)
	assert.Equal(t, money.MustParseDollars("0.4"), after.Bands[0].InputPerMTok)
	assert.Equal(t, money.MustParseDollars("1.8"), after.Bands[0].OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("0.8"),
		after.Bands[0].CacheCreation1hPerMTok)
}

func TestGenAIPricesConditionalPrecedenceAndUTCTimeOfDay(t *testing.T) {
	prices, err := ParseGenAIPrices([]byte(`[
		{
			"id": "offpeak",
			"name": "Off Peak",
			"api_pattern": "https://example.invalid",
			"model_match": {"contains": "night-model"},
			"models": [{
				"id": "night-model",
				"match": {"equals": "night-model"},
				"prices": [
					{"prices": {"input_mtok": 10}},
					{"constraint": {"start_time": "22:00:00+00:00", "end_time": "02:00:00+00:00"},
					 "prices": {"input_mtok": 2}},
					{"constraint": {"start_time": "23:00:00+00:00", "end_time": "00:00:00+00:00"},
					 "prices": {"input_mtok": 1}}
				]
			}]
		}
	]`))
	require.NoError(t, err)

	tests := []struct {
		name string
		at   time.Time
		want string
	}{
		{"before interval", time.Date(2026, 8, 1, 21, 59, 59, 0, time.UTC), "10"},
		{"cross-midnight start", time.Date(2026, 8, 1, 22, 0, 0, 0, time.UTC), "2"},
		{"last active wins", time.Date(2026, 8, 1, 23, 30, 0, 0, time.UTC), "1"},
		{"after midnight", time.Date(2026, 8, 2, 1, 59, 59, 0, time.UTC), "2"},
		{"end exclusive", time.Date(2026, 8, 2, 2, 0, 0, 0, time.UTC), "10"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := prices.Resolve("", "night-model", tt.at)
			require.True(t, ok)
			assert.Equal(t, money.MustParseDollars(tt.want), got.InputPerMTok)
		})
	}
}

func TestParseGenAIPricesAcceptsCurrentUpstreamRegexFeatures(t *testing.T) {
	prices, err := ParseGenAIPrices([]byte(`[
		{
			"id": "mistral",
			"name": "Mistral",
			"api_pattern": "https://example.invalid",
			"model_match": {"regex": "^(?![^/]+/)(?:mistral|codestral)"},
			"models": [{
				"id": "mistral-small",
				"match": {"starts_with": "mistral-small"},
				"prices": {"input_mtok": 1}
			}]
		}
	]`))
	require.NoError(t, err)

	_, ok := prices.Resolve("", "mistral-small-latest", time.Time{})
	assert.True(t, ok)
	_, ok = prices.Resolve("", "other/mistral-small-latest", time.Time{})
	assert.False(t, ok, "the upstream negative lookahead excludes provider prefixes")
}

func TestGenAIPricesRegexMatchingPreservesUpstreamCaseSensitivity(t *testing.T) {
	prices, err := ParseGenAIPrices([]byte(`[
		{
			"id": "case-sensitive",
			"name": "Case Sensitive",
			"api_pattern": "https://example.invalid",
			"model_match": {"regex": "^Model-[A-Z]+$"},
			"models": [{
				"id": "Model-ABC",
				"match": {"regex": "^Model-[A-Z]+$"},
				"prices": {"input_mtok": 1}
			}]
		}
	]`))
	require.NoError(t, err)

	_, ok := prices.Resolve("", "Model-ABC", time.Time{})
	assert.True(t, ok)
	_, ok = prices.Resolve("", "model-abc", time.Time{})
	assert.False(t, ok)
}

func TestGenAIPricesMixedScalarAndRegexCaseRules(t *testing.T) {
	prices, err := ParseGenAIPrices([]byte(`[
		{"id":"example", "model_match":{"starts_with":"öPEN-"}, "models":[
			{"id":"model", "match":{"and":[
				{"contains":"MoDeL"}, {"ends_with":"eNd"},
				{"or":[{"regex":"^ÖPEN-"},{"equals":"öpen-special-model-end"}]}
			]}, "prices":{"input_mtok":1}}
		]}
	]`))
	require.NoError(t, err)
	for _, tc := range []struct {
		model   string
		matches bool
	}{
		{"ÖPEN-MODEL-END", true},
		{"ÖPEN-model-end", true},
		{"öpen-special-MODEL-END", true},
		{"öpen-model-end", false},
		{"ÖPEN-other-end", false},
		{"ÖPEN-model-other", false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			_, matched := prices.Resolve("", tc.model, time.Time{})
			assert.Equal(t, tc.matches, matched)
		})
	}
}

func TestGenAIPricesCaseInsensitiveRulesKeepDeclarationOrder(t *testing.T) {
	prices, err := ParseGenAIPrices([]byte(`[
		{"id":"direct", "model_match":{"starts_with":"Direct-"},
		 "provider_match":{"contains":"GateWay"}, "models":[
			{"id":"specific", "match":{"contains":"-Pro-"}, "prices":{"input_mtok":3}},
			{"id":"broad", "match":{"starts_with":"DIRECT-"}, "prices":{"input_mtok":1}}
		]}
	]`))
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		provider string
		model    string
		want     string
		pattern  string
	}{
		{"first overlapping rule wins", "", "direct-PRO-v1", "3", "direct/specific"},
		{"later rule when first misses", "", "DIRECT-lite", "1", "direct/broad"},
		{"provider match ignores case", " My-GATEWAY ", "direct-pro-v1", "3", "direct/specific"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := prices.Resolve(tc.provider, tc.model, time.Time{})
			require.True(t, ok)
			assert.Equal(t, money.MustParseDollars(tc.want), got.InputPerMTok)
			assert.Equal(t, tc.pattern, got.ModelPattern)
		})
	}
}

func TestGenAIPricesPriceChangesListsEveryRateBoundary(t *testing.T) {
	prices, err := ParseGenAIPrices([]byte(`[
		{
			"id": "offpeak",
			"name": "Off Peak",
			"api_pattern": "https://example.invalid",
			"model_match": {"contains": "night-model"},
			"models": [{
				"id": "night-model",
				"match": {"equals": "night-model"},
				"prices": [
					{"prices": {"input_mtok": 10}},
					{"constraint": {"start_date": "2026-08-02"}, "prices": {"input_mtok": 8}},
					{"constraint": {"start_time": "22:00:00+00:00", "end_time": "02:00:00+00:00"},
					 "prices": {"input_mtok": 2}}
				]
			}]
		}
	]`))
	require.NoError(t, err)
	from := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	to := time.Date(2026, 8, 2, 23, 30, 0, 0, time.UTC)
	changes := prices.PriceChanges(from, to)
	assert.Equal(t, []time.Time{
		time.Date(2026, 8, 1, 22, 0, 0, 0, time.UTC),
		time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 8, 2, 2, 0, 0, 0, time.UTC),
		time.Date(2026, 8, 2, 22, 0, 0, 0, time.UTC),
	}, changes)
	// Between two adjacent boundaries every instant resolves alike.
	bounds := append(append([]time.Time{from}, changes...), to)
	for i := range len(bounds) - 1 {
		first, ok := prices.Resolve("", "night-model", bounds[i])
		require.True(t, ok)
		for at := bounds[i]; at.Before(bounds[i+1]); at = at.Add(7 * time.Minute) {
			got, ok := prices.Resolve("", "night-model", at)
			require.True(t, ok)
			assert.Equal(t, first.InputPerMTok, got.InputPerMTok, "at %s", at)
		}
	}
	assert.Empty(t, prices.PriceChanges(to, from))
}

func TestGenAIRegexMatchInSynctestBubbleLeavesNoClockGoroutine(t *testing.T) {
	prices, err := ParseGenAIPrices([]byte(`[
		{
			"id": "mistral",
			"name": "Mistral",
			"api_pattern": "https://example.invalid",
			"model_match": {"regex": "^(?![^/]+/)mistral"},
			"models": [{
				"id": "mistral-small",
				"match": {"regex": "^mistral-small-\\d+$"},
				"prices": {"input_mtok": 1}
			}]
		}
	]`))
	require.NoError(t, err)
	// Stop the shared clock so the match below must start it again.
	// synctest.Test panics when a goroutine started in the bubble is still
	// blocked after the test function returns.
	regexp2.StopTimeoutClock()
	synctest.Test(t, func(t *testing.T) {
		_, ok := prices.Resolve("", "mistral-small-2603", time.Time{})
		assert.True(t, ok)
	})
}

func TestGenAIRegexMatchStopsCatastrophicBacktracking(t *testing.T) {
	prices, err := ParseGenAIPrices([]byte(`[
		{
			"id": "example",
			"name": "Example",
			"api_pattern": "https://example.invalid",
			"model_match": {"regex": "^(a|aa)+$"},
			"models": [{
				"id": "example-model",
				"match": {"starts_with": "a"},
				"prices": {"input_mtok": 1}
			}]
		}
	]`))
	require.NoError(t, err)

	// Without MatchTimeout this backtracks through Fibonacci(80) paths.
	_, ok := prices.Resolve("", strings.Repeat("a", 80)+"b", time.Time{})
	assert.False(t, ok)
}
