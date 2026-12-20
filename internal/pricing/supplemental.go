package pricing

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"go.kenn.io/agentsview/internal/money"
)

// supplementalVersion identifies the curated supplemental alias set.
// It is folded into SeedVersion so the version-gated pricing seed
// re-runs on existing databases when this list changes. Version 2
// replaced the flat K2.6 rates on the date-ambiguous aliases
// (kimi-for-coding, daimon-kimi-code, daimon-kimi-messages) with
// date-based pricing: those names left the static set (the seed
// deletes their stale rows) and k3/k3-agent moved from K2.6 to K3
// rates. Version 3 removed moonshot/kimi-k3 after LiteLLM added it.
// Version 4 adds namespaced Codex mappings and a temporary Bedrock Astra
// fallback until the pinned LiteLLM snapshot includes it. Version 5 adds
// a StepFun step-5-preview row, which the pinned snapshot lacks. Version 6
// removes the temporary Bedrock Astra row now supplied by the snapshot.
// Version 7 adds a Muse Wonder row, which the pinned snapshot lacks.
// Version 8 adds an Amazon Bedrock Ergo 1.0 row under the model id OpenCode
// reports, which the pinned snapshot lacks.
const supplementalVersion = "8"

// Canonical pricing models runtime aliases resolve to.
// KimiK26Canonical exists in the embedded LiteLLM snapshot;
// KimiK3Canonical is seeded by the supplemental set below because the
// LiteLLM catalog lists only the provider-qualified Kimi K3 name.
// GPT56LunaCanonical is the catalog id for Codex Luna Reserve (gpt-reserve) and
// Codex auto-review (codex-auto-review), which Codex runs on GPT-5.6 Luna under
// API-key and Bedrock auth.
// The Bedrock constants are the standard catalog rows for namespaced Codex
// models that otherwise collide with provider-qualified variants.
// GPT6AstraCanonical is the catalog id for Codex's namespaced Astra model.
const (
	KimiK26Canonical           = "moonshot/kimi-k2.6"
	KimiK3Canonical            = "kimi-k3"
	GPT56LunaCanonical         = "gpt-5.6-luna"
	BedrockGPT54Canonical      = "bedrock_mantle/openai.gpt-5.4"
	BedrockGPT56LunaCanonical  = "bedrock_mantle/openai.gpt-5.6-luna"
	BedrockGPT56TerraCanonical = "bedrock_mantle/openai.gpt-5.6-terra"
	GPT6AstraCanonical         = "bedrock_mantle/openai.gpt-6-astra"
	GPTReserveModelName        = "gpt-reserve"
	CodexAutoReviewModelName   = "codex-auto-review"
	CodexGPT54ModelName        = "openai.gpt-5.4"
	CodexGPT56LunaModelName    = "openai.gpt-5.6-luna"
	CodexGPT56TerraModelName   = "openai.gpt-5.6-terra"
	CodexAstraModelName        = "openai.gpt-6-astra"
)

// KimiModelEraCutoff is the UTC instant at which the date-ambiguous
// Kimi aliases switched from K2.6 to K3. Rows strictly before the
// cutoff price at K2.6 rates; rows at or after it price at K3 rates.
// The cutoff is compared as an absolute instant, so offset-bearing
// timestamps (e.g. 2026-07-18T20:00:00-04:00) land on the correct
// side.
var KimiModelEraCutoff = time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC)

// kimiAmbiguousDateAliases are internal model names that carried K2.6
// before KimiModelEraCutoff and K3 after it: kimi-for-coding (Kimi
// CLI) and, by intent, daimon-kimi-code / daimon-kimi-messages (Kimi
// Work desktop daimon runtime), which ride the same backend model
// rollouts. No single flat rate can describe them, so they are priced
// per row by timestamp via CanonicalModelForDate and deliberately do
// NOT appear in the static supplemental set (a static row would shadow
// the date-based path on exact match).
var kimiAmbiguousDateAliases = []string{
	"daimon-kimi-code",
	"daimon-kimi-messages",
	"kimi-for-coding",
}

// FixedPricingAlias maps a producer-reported model name onto an
// existing catalog row at query time. The archived model string is
// left unchanged so usage breakdowns keep the reported identity.
type FixedPricingAlias struct {
	Name      string
	Canonical string
	// Exact preserves provider and region qualifiers on catalog model names.
	Exact bool
}

// fixedPricingAliases are timestamp-independent reported names that need a
// curated catalog target. Codex writes gpt-reserve for Luna Reserve turns and
// namespaced model ids that can collide with provider-qualified rows; Kimi Work
// writes k2d6-agent for the K2.6 era. Codex also writes codex-auto-review for
// auto-review threads and doesn't say which model serves them. Muse Code
// writes bare Muse Spark ids that match both the meta/ and openrouter/meta/
// catalog rows, so they map to Meta's own rows. LiteLLM lists Gemini 4 and
// Gemini Helium models only under provider-qualified prefixes (gemini/,
// vertex_ai/, github_copilot/), so bare Gemini 4, versionless Gemini element
// aliases (gemini-argon, gemini-carbon, gemini-hydrogen, gemini-neon), and
// gemini-helium ids map to Google's gemini/ rows for flat fallback while
// GenAI Prices still matches them through Google's provider rules. Both GenAI
// Prices and Google's LiteLLM rows list Gemini 3.1 Pro under
// gemini-3.1-pro-preview, so bare gemini-3.1-pro maps to that preview row
// instead of falling back to an unrelated provider row or going unpriced. A
// static supplemental rate row for these names would hide later catalog updates
// for the canonical model, including Pydantic time-window rates.
var fixedPricingAliases = []FixedPricingAlias{
	{Name: "k2d6-agent", Canonical: KimiK26Canonical},
	{Name: GPTReserveModelName, Canonical: GPT56LunaCanonical},
	{Name: CodexAutoReviewModelName, Canonical: GPT56LunaCanonical},
	{Name: CodexGPT54ModelName, Canonical: BedrockGPT54Canonical, Exact: true},
	{Name: CodexGPT56LunaModelName, Canonical: BedrockGPT56LunaCanonical, Exact: true},
	{Name: CodexGPT56TerraModelName, Canonical: BedrockGPT56TerraCanonical, Exact: true},
	{Name: CodexAstraModelName, Canonical: GPT6AstraCanonical, Exact: true},
	{Name: "muse-spark-1.1", Canonical: "meta/muse-spark-1.1", Exact: true},
	{Name: "muse-spark-1.2", Canonical: "meta/muse-spark-1.2", Exact: true},
	{Name: "muse-spark-1.3", Canonical: "meta/muse-spark-1.3", Exact: true},
	{Name: "muse-spark-1.2-contributor", Canonical: "meta/muse-spark-1.2-contributor", Exact: true},
	{Name: "muse-spark-1.3-contributor", Canonical: "meta/muse-spark-1.3-contributor", Exact: true},
	{Name: "gemini-3.1-pro", Canonical: "gemini-3.1-pro-preview", Exact: true},
	{Name: "gemini-argon", Canonical: "gemini/gemini-4-argon", Exact: true},
	{Name: "gemini-carbon", Canonical: "gemini/gemini-4-carbon", Exact: true},
	{Name: "gemini-helium", Canonical: "gemini/gemini-helium", Exact: true},
	{Name: "gemini-hydrogen", Canonical: "gemini/gemini-4-hydrogen", Exact: true},
	{Name: "gemini-neon", Canonical: "gemini/gemini-4-neon", Exact: true},
	{Name: "gemini-4-argon", Canonical: "gemini/gemini-4-argon", Exact: true},
	{Name: "gemini-4-carbon", Canonical: "gemini/gemini-4-carbon", Exact: true},
	{Name: "gemini-4-hydrogen", Canonical: "gemini/gemini-4-hydrogen", Exact: true},
	{Name: "gemini-4-neon", Canonical: "gemini/gemini-4-neon", Exact: true},
}

// DateAliasedModels returns the sorted unqualified date-ambiguous
// alias names, copied for caller safety. Used by the pricing seed
// (deleting stale flat rows) and by SQL backends that must compute the
// canonical price model inside an aggregate query.
func DateAliasedModels() []string {
	return slices.Clone(kimiAmbiguousDateAliases)
}

// configuredAliases holds the operator's custom_model_pricing price_as
// mappings, installed once at startup by SetConfiguredAliases.
type configuredAliases struct {
	aliases []FixedPricingAlias
	digest  string
}

var configured atomic.Pointer[configuredAliases]

// SetConfiguredAliases installs operator mappings from a reported model
// name to the catalog model it prices as, replacing any earlier set; nil
// clears them. A name containing "/" matches only exactly; a bare name
// also matches any provider-prefixed form, as non-Exact built-in aliases
// do. Configured mappings take precedence over the built-in ones.
func SetConfiguredAliases(priceAs map[string]string) {
	if len(priceAs) == 0 {
		configured.Store(nil)
		return
	}
	aliases := make([]FixedPricingAlias, 0, len(priceAs))
	for name, canonical := range priceAs {
		aliases = append(aliases, FixedPricingAlias{
			Name: name, Canonical: canonical, Exact: strings.Contains(name, "/"),
		})
	}
	// Exact names come first so they win over a bare name's prefix match.
	slices.SortFunc(aliases, func(a, b FixedPricingAlias) int {
		if a.Exact != b.Exact {
			if a.Exact {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	digest := sha256.New()
	for _, alias := range aliases {
		_, _ = digest.Write([]byte(alias.Name + "\x00" + alias.Canonical + "\x00"))
	}
	configured.Store(&configuredAliases{
		aliases: aliases, digest: hex.EncodeToString(digest.Sum(nil)),
	})
}

// ConfiguredAliasTarget returns the explicitly configured target for model.
func ConfiguredAliasTarget(model string) string {
	c := configured.Load()
	if c == nil {
		return ""
	}
	name := pricingAliasName(model)
	for _, alias := range c.aliases {
		if alias.Name == model || (!alias.Exact && alias.Name == name) {
			return alias.Canonical
		}
	}
	return ""
}

// ConfiguredAliasesDigest identifies configured mappings for cache invalidation.
func ConfiguredAliasesDigest() string {
	if c := configured.Load(); c != nil {
		return c.digest
	}
	return ""
}

// FixedPricingAliases returns the timestamp-independent reported-name
// mappings, copied for caller safety. ClickHouse renders these as SQL CASE
// arms so aggregate usage prices the same canonical models as SQLite.
func FixedPricingAliases() []FixedPricingAlias {
	return slices.Clone(fixedPricingAliases)
}

// KimiK26Aliases returns the sorted unqualified aliases that always resolve
// to the canonical K2.6 pricing model.
func KimiK26Aliases() []string {
	out := make([]string, 0, 1)
	for _, alias := range fixedPricingAliases {
		if alias.Canonical == KimiK26Canonical {
			out = append(out, alias.Name)
		}
	}
	return out
}

// isDateAliasedModel reports whether model is one of the
// date-ambiguous aliases. A provider prefix is ignored
// ("kimi-code/kimi-for-coding" is the same alias), matching how
// ResolveMatch strips provider prefixes in its canonical fallback.
func isDateAliasedModel(model string) bool {
	return slices.Contains(kimiAmbiguousDateAliases, pricingAliasName(model))
}

// FixedCanonicalModel returns the timestamp-independent catalog target for
// model, or "" when model is not a fixed alias.
func FixedCanonicalModel(model string) string {
	name := pricingAliasName(model)
	for _, alias := range fixedPricingAliases {
		if alias.Name == model || (!alias.Exact && alias.Name == name) {
			return alias.Canonical
		}
	}
	return ""
}

func pricingAliasName(model string) string {
	if _, after, ok := strings.CutLast(model, "/"); ok {
		return after
	}
	return model
}

// CanonicalModelForDate maps a producer-reported runtime alias to its
// canonical pricing model. Fixed aliases always map to their catalog
// target. Date-ambiguous Kimi aliases map to KimiK26Canonical before
// KimiModelEraCutoff and KimiK3Canonical at or after it. It returns ""
// for any other model. A zero time falls back to the post-cutoff K3
// model only for date-ambiguous aliases.
func CanonicalModelForDate(model string, t time.Time) string {
	if canonical := FixedCanonicalModel(model); canonical != "" {
		return canonical
	}
	if !isDateAliasedModel(model) {
		return ""
	}
	if t.IsZero() || !t.Before(KimiModelEraCutoff) {
		return KimiK3Canonical
	}
	return KimiK26Canonical
}

// CanonicalModelForTimestamp is CanonicalModelForDate for rows whose timestamp
// is stored as RFC3339/RFC3339Nano. Fixed aliases do not require a timestamp;
// an empty or unparseable timestamp falls back to K3 only for date-ambiguous
// aliases.
func CanonicalModelForTimestamp(model, ts string) string {
	if canonical := FixedCanonicalModel(model); canonical != "" {
		return canonical
	}
	if !isDateAliasedModel(model) {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return KimiK3Canonical
	}
	return CanonicalModelForDate(model, t)
}

// supplementalPricing lists curated pricing fallbacks for model names
// that are absent from the pinned LiteLLM snapshot, so sessions priced
// through them would otherwise report $0 before a live refresh.
//
// The Kimi rates below are ESTIMATES at the Kimi K3 list pricing (input
// 3.00, output 15.00, cache creation 0, cache read 0.30 per MTok):
// the Kimi CLI reports k3 and kimi-k3, and Kimi Work (the kimi-desktop
// daimon runtime) reports k3-agent, none of which carry public rate
// cards. LiteLLM now lists moonshot/kimi-k3, so that qualified name
// comes from the snapshot. CanonicalModelForDate maps date-ambiguous
// aliases onto the unqualified kimi-k3 row below. The seed upserts
// these rows like any other fallback row, so a later LiteLLM refresh
// still overwrites them if upstream lists the real models.
var supplementalPricing = []ModelPricing{
	{
		ModelPattern:         "k3",
		InputPerMTok:         money.MustParseDollars("3.00"),
		OutputPerMTok:        money.MustParseDollars("15.00"),
		CacheCreationPerMTok: money.Money{},
		CacheReadPerMTok:     money.MustParseDollars("0.30"),
	},
	{
		ModelPattern:         "k3-agent",
		InputPerMTok:         money.MustParseDollars("3.00"),
		OutputPerMTok:        money.MustParseDollars("15.00"),
		CacheCreationPerMTok: money.Money{},
		CacheReadPerMTok:     money.MustParseDollars("0.30"),
	},
	{
		ModelPattern:         "kimi-k3",
		InputPerMTok:         money.MustParseDollars("3.00"),
		OutputPerMTok:        money.MustParseDollars("15.00"),
		CacheCreationPerMTok: money.Money{},
		CacheReadPerMTok:     money.MustParseDollars("0.30"),
	},
	{
		// StepFun publishes step-5-preview at input 1.00 (cache miss,
		// which includes writing new content to the cache), cache read
		// 0.05, and output 2.70 USD per MTok; read 2026-09-21 from
		// https://platform.stepfun.ai/docs/en/guides/pricing/details.
		ModelPattern:         "step-5-preview",
		InputPerMTok:         money.MustParseDollars("1.00"),
		OutputPerMTok:        money.MustParseDollars("2.70"),
		CacheCreationPerMTok: money.MustParseDollars("1.00"),
		CacheReadPerMTok:     money.MustParseDollars("0.05"),
	},
	{
		// Meta publishes muse-wonder-1.0 at input 4.00, cached input 0.20,
		// and output 20.00 USD per MTok; read 2026-10-13 from
		// https://dev.meta.ai/docs/pricing-rate-limits. No cache-write fee
		// is listed, so cache creation bills at the input rate.
		ModelPattern:         "muse-wonder-1.0",
		InputPerMTok:         money.MustParseDollars("4.00"),
		OutputPerMTok:        money.MustParseDollars("20.00"),
		CacheCreationPerMTok: money.MustParseDollars("4.00"),
		CacheReadPerMTok:     money.MustParseDollars("0.20"),
	},
	{
		// Amazon Bedrock publishes Ergo 1.0 Global cross-Region Standard
		// rates at input 1.00, output 3.00, cache read 0.03, and cache
		// write 1.25 USD per MTok; read 2026-12-16 from
		// https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-amazon-ergo-1-0.html.
		// Vercel AI Gateway exposes the same Bedrock default under the
		// model id OpenCode reports, amazon/ergo-1.0, whose provider
		// spelling the pinned LiteLLM snapshot lacks.
		ModelPattern:         "amazon/ergo-1.0",
		InputPerMTok:         money.MustParseDollars("1.00"),
		OutputPerMTok:        money.MustParseDollars("3.00"),
		CacheCreationPerMTok: money.MustParseDollars("1.25"),
		CacheReadPerMTok:     money.MustParseDollars("0.03"),
	},
}

// SupplementalPricing returns the curated fallback set, copied for caller
// safety. It is already folded into FallbackPricing; this accessor
// exists for tests and diagnostics that need the supplementals alone.
func SupplementalPricing() []ModelPricing {
	return cloneModelPricing(supplementalPricing)
}
