package pricing

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/money"
)

// TestSupplementalPricing_KimiK3StaticAliases pins the curated static
// alias set: the flat-rate internal names reported by the Kimi CLI
// (k3, kimi-k3) and Kimi Work (k3-agent), all at the K3 list pricing.
// The date-ambiguous aliases (kimi-for-coding, daimon-kimi-code,
// daimon-kimi-messages) must NOT appear here — a static exact-match row
// would shadow CanonicalModelForDate.
func TestSupplementalPricing_KimiK3StaticAliases(t *testing.T) {
	supplementals := SupplementalPricing()

	byPattern := make(map[string]ModelPricing)
	for _, p := range supplementals {
		byPattern[p.ModelPattern] = p
	}

	want := ModelPricing{
		InputPerMTok:         money.MustParseDollars("3.00"),
		OutputPerMTok:        money.MustParseDollars("15.00"),
		CacheCreationPerMTok: money.Money{},
		CacheReadPerMTok:     money.MustParseDollars("0.30"),
	}
	for _, model := range []string{
		"k3",
		"k3-agent",
		"kimi-k3",
	} {
		got, ok := byPattern[model]
		require.True(t, ok, "supplemental alias %q missing", model)
		want.ModelPattern = model
		assertFlatPricing(t, want, got)
	}

	for _, model := range DateAliasedModels() {
		_, ok := byPattern[model]
		assert.False(t, ok,
			"date-ambiguous alias %q must not have a static row", model)
	}
	_, ok := byPattern[GPTReserveModelName]
	assert.False(t, ok,
		"gpt-reserve must not have a static row; it prices through %s",
		GPT56LunaCanonical)
	_, ok = byPattern[CodexAutoReviewModelName]
	assert.False(t, ok,
		"codex-auto-review must not have a static row; it prices through %s",
		GPT56LunaCanonical)
}

// TestSupplementalPricing_StepFunStep5Preview pins the curated StepFun
// row. The pinned LiteLLM snapshot has no stepfun entries at all, so a
// step-5-preview session otherwise reports unpriced. Rates are
// StepFun's published USD list prices, read 2026-09-21 from
// <https://platform.stepfun.ai/docs/en/guides/pricing/details>. That
// page notes the cache-miss input price includes writing new content
// to the cache, so cache creation bills at the input rate.
func TestSupplementalPricing_StepFunStep5Preview(t *testing.T) {
	fallback := requireEmbeddedFallbackPricing(t)
	byPattern := make(map[string]ModelPricing, len(fallback))
	for _, p := range fallback {
		byPattern[p.ModelPattern] = p
	}

	want := ModelPricing{
		ModelPattern:         "step-5-preview",
		InputPerMTok:         money.MustParseDollars("1.00"),
		OutputPerMTok:        money.MustParseDollars("2.70"),
		CacheCreationPerMTok: money.MustParseDollars("1.00"),
		CacheReadPerMTok:     money.MustParseDollars("0.05"),
	}
	// The bare name and the provider-qualified spelling both resolve to
	// the same curated row.
	for _, model := range []string{"step-5-preview", "stepfun/step-5-preview"} {
		got, ok := Resolve(byPattern, model)
		require.True(t, ok, "Resolve(%q) found no pricing", model)
		assertFlatPricing(t, want, got)
	}

	// An unrelated model keeps resolving to its own catalog row.
	var unrelated ModelPricing
	for _, p := range requireEmbeddedFallbackSnapshot(t).Models {
		if p.ModelPattern == "claude-opus-4-6" {
			unrelated = p
			break
		}
	}
	require.NotEmpty(t, unrelated.ModelPattern)
	got, ok := Resolve(byPattern, unrelated.ModelPattern)
	require.True(t, ok, "unrelated model %q should still resolve",
		unrelated.ModelPattern)
	assert.Equal(t, unrelated, got)
}

// TestSupplementalPricing_AmazonErgo pins the curated Amazon Ergo 1.0
// row. OpenCode reports amazon/ergo-1.0 through Vercel AI Gateway, while
// the pinned LiteLLM snapshot lists only provider-qualified Bedrock ids.
// Rates are Amazon Bedrock's Global cross-Region Standard list prices,
// read 2026-12-16 from
// <https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-amazon-ergo-1-0.html>.
func TestSupplementalPricing_AmazonErgo(t *testing.T) {
	fallback := requireEmbeddedFallbackPricing(t)
	byPattern := make(map[string]ModelPricing, len(fallback))
	for _, p := range fallback {
		byPattern[p.ModelPattern] = p
	}

	want := ModelPricing{
		ModelPattern:         "amazon/ergo-1.0",
		InputPerMTok:         money.MustParseDollars("1.00"),
		OutputPerMTok:        money.MustParseDollars("3.00"),
		CacheCreationPerMTok: money.MustParseDollars("1.25"),
		CacheReadPerMTok:     money.MustParseDollars("0.03"),
	}
	match := ResolveMatch("amazon/ergo-1.0", byPattern)
	require.True(t, match.OK, "ResolveMatch(amazon/ergo-1.0) found no pricing")
	assert.Equal(t, want.ModelPattern, match.Pattern)
	assertFlatPricing(t, want, match.Value)
}

// TestPricingMuseModels pins how Muse Code's reported model ids price.
// Bare Muse Spark ids match both meta/ and openrouter/meta/ catalog rows,
// so fixed aliases send them to Meta's rows. Muse Wonder is absent from
// the snapshot and uses Meta's published rate, read 2026-10-13 from
// <https://dev.meta.ai/docs/pricing-rate-limits>.
func TestPricingMuseModels(t *testing.T) {
	fallback := requireEmbeddedFallbackPricing(t)
	byPattern := make(map[string]ModelPricing, len(fallback))
	for _, p := range fallback {
		byPattern[p.ModelPattern] = p
	}
	tests := []struct {
		model       string
		wantPattern string
		wantInput   string
		wantOutput  string
		wantRead    string
	}{
		{"muse-spark-1.1", "meta/muse-spark-1.1", "1.25", "4.25", "0.15"},
		{"muse-spark-1.2", "meta/muse-spark-1.2", "1.25", "4.25", "0.15"},
		{"muse-spark-1.3", "meta/muse-spark-1.3", "1.25", "4.25", "0.15"},
		{"muse-spark-1.2-contributor", "meta/muse-spark-1.2-contributor", "0.10", "0.20", "0.002"},
		{"muse-spark-1.3-contributor", "meta/muse-spark-1.3-contributor", "0.10", "0.20", "0.002"},
		{"meta/muse-spark-1.3", "meta/muse-spark-1.3", "1.25", "4.25", "0.15"},
		{"muse-wonder-1.0", "muse-wonder-1.0", "4.00", "20.00", "0.20"},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			model := tt.model
			if canonical := CanonicalModelForDate(model, time.Time{}); canonical != "" {
				model = canonical
			}
			match := ResolveMatch(model, byPattern)
			require.True(t, match.OK, "%q found no pricing", tt.model)
			assert.Equal(t, tt.wantPattern, match.Pattern)
			assert.Equal(t, money.MustParseDollars(tt.wantInput), match.Value.InputPerMTok)
			assert.Equal(t, money.MustParseDollars(tt.wantOutput), match.Value.OutputPerMTok)
			assert.Equal(t, money.MustParseDollars(tt.wantRead), match.Value.CacheReadPerMTok)
		})
	}
}

// TestPricingGemini4Models verifies that bare Gemini 4 model ids resolve to
// Google's gemini/ catalog rows instead of tying across competing provider
// prefixes (gemini/, vertex_ai/, github_copilot/).
func TestPricingGemini4Models(t *testing.T) {
	byPattern := map[string]ModelPricing{
		"gemini/gemini-4-argon": {
			ModelPattern:     "gemini/gemini-4-argon",
			InputPerMTok:     money.MustParseDollars("2"),
			OutputPerMTok:    money.MustParseDollars("10"),
			CacheReadPerMTok: money.MustParseDollars("0.1"),
		},
		"vertex_ai/gemini-4-argon": {
			ModelPattern:     "vertex_ai/gemini-4-argon",
			InputPerMTok:     money.MustParseDollars("2"),
			OutputPerMTok:    money.MustParseDollars("10"),
			CacheReadPerMTok: money.MustParseDollars("0.1"),
		},
		"gemini/gemini-4-carbon": {
			ModelPattern:     "gemini/gemini-4-carbon",
			InputPerMTok:     money.MustParseDollars("2"),
			OutputPerMTok:    money.MustParseDollars("10"),
			CacheReadPerMTok: money.MustParseDollars("0.1"),
		},
		"github_copilot/gemini-4-carbon": {
			ModelPattern:     "github_copilot/gemini-4-carbon",
			InputPerMTok:     money.MustParseDollars("2"),
			OutputPerMTok:    money.MustParseDollars("10"),
			CacheReadPerMTok: money.MustParseDollars("0.1"),
		},
		"gemini/gemini-4-hydrogen": {
			ModelPattern:     "gemini/gemini-4-hydrogen",
			InputPerMTok:     money.MustParseDollars("1.5"),
			OutputPerMTok:    money.MustParseDollars("7.5"),
			CacheReadPerMTok: money.MustParseDollars("0.075"),
		},
		"vertex_ai/gemini-4-hydrogen": {
			ModelPattern:     "vertex_ai/gemini-4-hydrogen",
			InputPerMTok:     money.MustParseDollars("1.5"),
			OutputPerMTok:    money.MustParseDollars("7.5"),
			CacheReadPerMTok: money.MustParseDollars("0.075"),
		},
		"gemini/gemini-4-neon": {
			ModelPattern:     "gemini/gemini-4-neon",
			InputPerMTok:     money.MustParseDollars("3"),
			OutputPerMTok:    money.MustParseDollars("15"),
			CacheReadPerMTok: money.MustParseDollars("0.15"),
		},
		"vertex_ai/gemini-4-neon": {
			ModelPattern:     "vertex_ai/gemini-4-neon",
			InputPerMTok:     money.MustParseDollars("3"),
			OutputPerMTok:    money.MustParseDollars("15"),
			CacheReadPerMTok: money.MustParseDollars("0.15"),
		},
		"github_copilot/gemini-4-neon": {
			ModelPattern:     "github_copilot/gemini-4-neon",
			InputPerMTok:     money.MustParseDollars("3"),
			OutputPerMTok:    money.MustParseDollars("15"),
			CacheReadPerMTok: money.MustParseDollars("0.15"),
		},
		"gemini/gemini-helium": {
			ModelPattern:     "gemini/gemini-helium",
			InputPerMTok:     money.MustParseDollars("1.5"),
			OutputPerMTok:    money.MustParseDollars("7.5"),
			CacheReadPerMTok: money.MustParseDollars("0.075"),
		},
		"vertex_ai/gemini-helium": {
			ModelPattern:     "vertex_ai/gemini-helium",
			InputPerMTok:     money.MustParseDollars("1.5"),
			OutputPerMTok:    money.MustParseDollars("7.5"),
			CacheReadPerMTok: money.MustParseDollars("0.075"),
		},
		"github_copilot/gemini-helium": {
			ModelPattern:     "github_copilot/gemini-helium",
			InputPerMTok:     money.MustParseDollars("1.5"),
			OutputPerMTok:    money.MustParseDollars("7.5"),
			CacheReadPerMTok: money.MustParseDollars("0.075"),
		},
	}

	tests := []struct {
		model       string
		wantPattern string
		wantInput   string
		wantOutput  string
		wantRead    string
	}{
		{"gemini-4-argon", "gemini/gemini-4-argon", "2", "10", "0.1"},
		{"gemini-4-carbon", "gemini/gemini-4-carbon", "2", "10", "0.1"},
		{"gemini-4-hydrogen", "gemini/gemini-4-hydrogen", "1.5", "7.5", "0.075"},
		{"gemini-4-neon", "gemini/gemini-4-neon", "3", "15", "0.15"},
		{"gemini-argon", "gemini/gemini-4-argon", "2", "10", "0.1"},
		{"gemini-carbon", "gemini/gemini-4-carbon", "2", "10", "0.1"},
		{"gemini-helium", "gemini/gemini-helium", "1.5", "7.5", "0.075"},
		{"gemini-hydrogen", "gemini/gemini-4-hydrogen", "1.5", "7.5", "0.075"},
		{"gemini-neon", "gemini/gemini-4-neon", "3", "15", "0.15"},
		{"vertex_ai/gemini-4-neon", "vertex_ai/gemini-4-neon", "3", "15", "0.15"},
		{"vertex_ai/gemini-helium", "vertex_ai/gemini-helium", "1.5", "7.5", "0.075"},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			model := tt.model
			if canonical := CanonicalModelForDate(model, time.Time{}); canonical != "" {
				model = canonical
			}
			match := ResolveMatch(model, byPattern)
			require.True(t, match.OK, "%q found no pricing", tt.model)
			assert.Equal(t, tt.wantPattern, match.Pattern)
			assert.Equal(t, money.MustParseDollars(tt.wantInput), match.Value.InputPerMTok)
			assert.Equal(t, money.MustParseDollars(tt.wantOutput), match.Value.OutputPerMTok)
			assert.Equal(t, money.MustParseDollars(tt.wantRead), match.Value.CacheReadPerMTok)
		})
	}
}

// TestPricingGemini31Pro verifies that bare gemini-3.1-pro resolves to
// Google's gemini-3.1-pro-preview catalog row (including its >200k band),
// while provider-qualified spellings pass through untouched.
func TestPricingGemini31Pro(t *testing.T) {
	assert.Equal(t, "gemini-3.1-pro-preview",
		CanonicalModelForDate("gemini-3.1-pro", time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)))
	assert.Equal(t, "gemini-3.1-pro-preview",
		CanonicalModelForDate("gemini-3.1-pro", time.Time{}))
	assert.Empty(t, CanonicalModelForDate("deepinfra/google/gemini-3.1-pro", time.Time{}))
	assert.Empty(t, CanonicalModelForDate("vertex_ai/gemini-3.1-pro", time.Time{}))

	fallback := requireEmbeddedFallbackPricing(t)
	byPattern := make(map[string]ModelPricing, len(fallback))
	for _, p := range fallback {
		byPattern[p.ModelPattern] = p
	}
	model := CanonicalModelForDate("gemini-3.1-pro", time.Time{})
	match := ResolveMatch(model, byPattern)
	require.True(t, match.OK, "gemini-3.1-pro should resolve via %q", model)
	assert.Equal(t, "gemini-3.1-pro-preview", match.Pattern)
	assert.Equal(t, money.MustParseDollars("2"), match.Value.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("12"), match.Value.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("0.2"), match.Value.CacheReadPerMTok)
	require.Len(t, match.Value.Bands, 1)
	assert.Equal(t, 200_000, match.Value.Bands[0].AboveInputTokens)
	assert.Equal(t, money.MustParseDollars("4"), match.Value.Bands[0].InputPerMTok)
	assert.Equal(t, money.MustParseDollars("18"), match.Value.Bands[0].OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("0.4"), match.Value.Bands[0].CacheReadPerMTok)
}

func TestKimiK26Aliases(t *testing.T) {
	assert.Equal(t, []string{"k2d6-agent"}, KimiK26Aliases())
}

func TestCanonicalModelForDate(t *testing.T) {
	pre := time.Date(2026, 7, 18, 23, 59, 59, 0, time.UTC)
	at := time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC)
	post := time.Date(2026, 7, 19, 0, 0, 1, 0, time.UTC)
	// Same instant as the cutoff, written with a non-UTC offset.
	atOffset := time.Date(2026, 7, 18, 20, 0, 0, 0,
		time.FixedZone("UTC-4", -4*60*60))

	tests := []struct {
		name  string
		model string
		t     time.Time
		want  string
	}{
		{"kimi-for-coding before cutoff", "kimi-for-coding", pre, KimiK26Canonical},
		{"kimi-for-coding at cutoff", "kimi-for-coding", at, KimiK3Canonical},
		{"kimi-for-coding after cutoff", "kimi-for-coding", post, KimiK3Canonical},
		{"kimi-for-coding at cutoff with offset", "kimi-for-coding", atOffset, KimiK3Canonical},
		{"kimi-for-coding zero time falls back to K3", "kimi-for-coding", time.Time{}, KimiK3Canonical},
		{"daimon-kimi-code before cutoff", "daimon-kimi-code", pre, KimiK26Canonical},
		{"daimon-kimi-code after cutoff", "daimon-kimi-code", post, KimiK3Canonical},
		{"daimon-kimi-messages before cutoff", "daimon-kimi-messages", pre, KimiK26Canonical},
		{"daimon-kimi-messages after cutoff", "daimon-kimi-messages", post, KimiK3Canonical},
		{"provider-prefixed alias before cutoff", "kimi-code/kimi-for-coding", pre, KimiK26Canonical},
		{"provider-prefixed alias after cutoff", "kimi-code/kimi-for-coding", post, KimiK3Canonical},
		{"explicit K2.6 agent alias before cutoff", "k2d6-agent", pre, KimiK26Canonical},
		{"explicit K2.6 agent alias after cutoff", "k2d6-agent", post, KimiK26Canonical},
		{"provider-prefixed explicit K2.6 alias", "daimon/k2d6-agent", post, KimiK26Canonical},
		{"gpt-reserve maps to Luna before cutoff", GPTReserveModelName, pre, GPT56LunaCanonical},
		{"gpt-reserve maps to Luna after cutoff", GPTReserveModelName, post, GPT56LunaCanonical},
		{"gpt-reserve ignores zero time", GPTReserveModelName, time.Time{}, GPT56LunaCanonical},
		{"provider-prefixed gpt-reserve", "openai/" + GPTReserveModelName, post, GPT56LunaCanonical},
		{"codex-auto-review maps to Luna", CodexAutoReviewModelName, post, GPT56LunaCanonical},
		{"codex-auto-review ignores zero time", CodexAutoReviewModelName, time.Time{}, GPT56LunaCanonical},
		{"provider-prefixed codex-auto-review", "openai/" + CodexAutoReviewModelName, post, GPT56LunaCanonical},
		{"near-miss codex-auto-reviewer passes through", "codex-auto-reviewer", post, ""},
		{"near-miss codex-auto-review-preview passes through", "codex-auto-review-preview", post, ""},
		{"Codex GPT-5.4 maps to standard Bedrock model", CodexGPT54ModelName, post, BedrockGPT54Canonical},
		{"Codex GPT-5.6 Luna maps to standard Bedrock model", CodexGPT56LunaModelName, post, BedrockGPT56LunaCanonical},
		{"Codex GPT-5.6 Terra maps to standard Bedrock model", CodexGPT56TerraModelName, post, BedrockGPT56TerraCanonical},
		{"Codex Astra maps to Bedrock model", "openai.gpt-6-astra", post, "bedrock_mantle/openai.gpt-6-astra"},
		{"qualified Bedrock model passes through", "bedrock_mantle/openai.gpt-5.4", post, ""},
		{"GovCloud model passes through", "bedrock_mantle/us-gov-west-1/openai.gpt-5.4", post, ""},
		{"flat k3 alias is not date-ambiguous", "k3", pre, ""},
		{"flat k3-agent alias is not date-ambiguous", "k3-agent", pre, ""},
		{"canonical k2.6 model passes through", KimiK26Canonical, pre, ""},
		{"canonical k3 model passes through", KimiK3Canonical, post, ""},
		{"unknown model passes through", "claude-opus-4-8", pre, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want,
				CanonicalModelForDate(tt.model, tt.t))
		})
	}
}

func TestCanonicalModelForTimestamp(t *testing.T) {
	tests := []struct {
		name  string
		model string
		ts    string
		want  string
	}{
		{"before cutoff", "kimi-for-coding", "2026-07-18T12:00:00Z", KimiK26Canonical},
		{"before cutoff with nanos", "kimi-for-coding", "2026-07-18T23:59:59.999Z", KimiK26Canonical},
		{"at cutoff", "kimi-for-coding", "2026-07-19T00:00:00Z", KimiK3Canonical},
		{"after cutoff", "kimi-for-coding", "2026-07-20T12:00:00Z", KimiK3Canonical},
		{"offset timestamp at cutoff instant", "kimi-for-coding", "2026-07-18T20:00:00-04:00", KimiK3Canonical},
		{"empty timestamp falls back to K3", "kimi-for-coding", "", KimiK3Canonical},
		{"garbage timestamp falls back to K3", "kimi-for-coding", "not-a-time", KimiK3Canonical},
		{"explicit K2.6 alias ignores timestamp", "k2d6-agent", "not-a-time", KimiK26Canonical},
		{"gpt-reserve ignores garbage timestamp", GPTReserveModelName, "not-a-time", GPT56LunaCanonical},
		{"codex-auto-review ignores garbage timestamp", CodexAutoReviewModelName, "not-a-time", GPT56LunaCanonical},
		{"Codex GPT-5.6 Luna ignores garbage timestamp", CodexGPT56LunaModelName, "not-a-time", BedrockGPT56LunaCanonical},
		{"non-alias passes through", "k3", "2026-07-18T12:00:00Z", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want,
				CanonicalModelForTimestamp(tt.model, tt.ts))
		})
	}
}

// TestFallbackPricing_IncludesSupplementals proves the supplementals
// ride the same FallbackPricing set every seed path consumes, so the
// aliases reach the server seed, CLI seed, postgres, clickhouse, and the
// in-memory fallback rate maps consistently.
func TestFallbackPricing_IncludesSupplementals(t *testing.T) {
	byPattern := make(map[string]ModelPricing)
	for _, p := range requireEmbeddedFallbackPricing(t) {
		byPattern[p.ModelPattern] = p
	}

	for _, p := range SupplementalPricing() {
		got, ok := byPattern[p.ModelPattern]
		require.True(t, ok,
			"supplemental %q missing from FallbackPricing", p.ModelPattern)
		assert.Equal(t, p, got)
	}
}

// TestFallbackPricing_AliasTargetsResolvable proves every canonical model
// runtime aliases map onto exists in the fallback set.
func TestFallbackPricing_AliasTargetsResolvable(t *testing.T) {
	byPattern := make(map[string]ModelPricing)
	for _, p := range requireEmbeddedFallbackPricing(t) {
		byPattern[p.ModelPattern] = p
	}
	for _, model := range []string{
		KimiK26Canonical,
		KimiK3Canonical,
		GPT56LunaCanonical,
		BedrockGPT54Canonical,
		BedrockGPT56LunaCanonical,
		BedrockGPT56TerraCanonical,
		GPT6AstraCanonical,
		"gemini-3.1-pro-preview",
	} {
		_, ok := byPattern[model]
		require.True(t, ok,
			"alias target %q missing from FallbackPricing", model)
	}

	astra := byPattern[GPT6AstraCanonical]
	assert.Equal(t, money.MustParseDollars("11"), astra.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("55"), astra.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("13.75"),
		astra.CacheCreationPerMTok)
	assert.Equal(t, money.MustParseDollars("1.1"), astra.CacheReadPerMTok)
	require.Len(t, astra.Bands, 1)
	assert.Equal(t, PricingBand{
		AboveInputTokens:     272_000,
		InputPerMTok:         money.MustParseDollars("22"),
		OutputPerMTok:        money.MustParseDollars("82.5"),
		CacheCreationPerMTok: money.MustParseDollars("27.5"),
		CacheReadPerMTok:     money.MustParseDollars("2.2"),
	}, astra.Bands[0])
}

// TestFallbackPricing_SupplementalsDoNotCollideWithSnapshot guards
// against a supplemental alias shadowing (or being shadowed by) a real
// snapshot entry: duplicate patterns would make seeded rates depend on
// sort order.
func TestFallbackPricing_SupplementalsDoNotCollideWithSnapshot(t *testing.T) {
	snapshot := requireEmbeddedFallbackSnapshot(t)
	snapshotPatterns := make(map[string]struct{}, len(snapshot.Models))
	for _, p := range snapshot.Models {
		snapshotPatterns[p.ModelPattern] = struct{}{}
	}
	for _, p := range SupplementalPricing() {
		_, clash := snapshotPatterns[p.ModelPattern]
		assert.False(t, clash,
			"supplemental %q duplicates a snapshot model; drop the alias", p.ModelPattern)
	}
}

// TestSeedVersion_FoldsInSupplementalVersion pins the seed-gate
// contract: SeedVersion must differ from the bare snapshot version so
// databases seeded by an older binary re-seed when supplementals are
// added, and it must embed the supplemental version so future
// supplemental changes also bump it.
func TestSeedVersion_FoldsInSupplementalVersion(t *testing.T) {
	snapshot := requireEmbeddedFallbackSnapshot(t)
	assert.Equal(t, snapshot.Version, FallbackVersion)
	assert.True(t, strings.HasPrefix(SeedVersion, FallbackVersion+"+supplemental-"),
		"SeedVersion %q must be FallbackVersion plus a supplemental suffix",
		SeedVersion)
	assert.NotEqual(t, FallbackVersion, SeedVersion,
		"SeedVersion must differ from FallbackVersion")
}

func TestSetConfiguredAliases(t *testing.T) {
	t.Cleanup(func() { SetConfiguredAliases(nil) })
	SetConfiguredAliases(map[string]string{
		"gateway-sol":       "gpt-6-sol",
		"gateway/exact-sol": "gpt-6.1-sol",
		"exact-sol":         "gpt-5.6-sol",
	})
	for model, want := range map[string]string{
		"gateway-sol":       "gpt-6-sol",
		"any/gateway-sol":   "gpt-6-sol",
		"gateway/exact-sol": "gpt-6.1-sol",
		"other/exact-sol":   "gpt-5.6-sol",
		"gateway-sol-2":     "",
	} {
		assert.Equal(t, want, ConfiguredAliasTarget(model), model)
	}
}

func TestFixedPricingAliasesReturnsCopy(t *testing.T) {
	first := FixedPricingAliases()
	require.NotEmpty(t, first)
	first[0].Name = "mutated"
	assert.NotEqual(t, "mutated", FixedPricingAliases()[0].Name,
		"FixedPricingAliases must return an independent copy")
}

func TestSupplementalPricing_ReturnsCopy(t *testing.T) {
	first := SupplementalPricing()
	require.NotEmpty(t, first)
	original := first[0].InputPerMTok
	first[0].InputPerMTok = money.Money{Microdollars: -1}
	assert.Equal(t, original, SupplementalPricing()[0].InputPerMTok,
		"SupplementalPricing must return an independent copy")
}
