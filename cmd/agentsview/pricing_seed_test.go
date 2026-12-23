package main

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/pricingrefresh"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func upsertPricingForTest(
	t *testing.T, database *db.DB, prices []pricing.ModelPricing,
) {
	t.Helper()
	rows := make([]db.ModelPricing, len(prices))
	for i, p := range prices {
		rows[i] = db.ModelPricing{
			ModelPattern:         p.ModelPattern,
			InputPerMTok:         p.InputPerMTok,
			OutputPerMTok:        p.OutputPerMTok,
			CacheCreationPerMTok: p.CacheCreationPerMTok,
			CacheReadPerMTok:     p.CacheReadPerMTok,
		}
	}
	require.NoError(t, database.UpsertModelPricing(rows))
}

// TestSeedFallbackPricing_UpgradesExistingDBWithSupplementals proves the
// upgrade path: a database seeded by an older binary (stored meta equals
// the bare snapshot version) re-seeds on startup, picking up the
// supplemental flat K3 aliases without a resync.
func TestSeedFallbackPricing_UpgradesExistingDBWithSupplementals(t *testing.T) {
	t.Parallel()
	database := newTestDB(t)

	// Simulate a DB seeded by the pre-supplemental binary: meta holds
	// the bare snapshot version and the alias rows are absent.
	require.NoError(t, database.SetPricingMeta("_fallback_version", pricing.FallbackVersion))

	require.NoError(t, pricingrefresh.SeedFallback(database))

	for _, model := range []string{
		"k3",
		"k3-agent",
		"kimi-k3",
		"moonshot/kimi-k3",
	} {
		row, err := database.GetModelPricing(model)
		require.NoError(t, err)
		require.NotNil(t, row, "supplemental %q must be seeded", model)
		assert.Equal(t, money.MustParseDollars("3.00"), row.InputPerMTok,
			"%s input rate", model)
		assert.Equal(t, money.MustParseDollars("15.00"), row.OutputPerMTok,
			"%s output rate", model)
		assert.Zero(t, row.CacheCreationPerMTok, "%s cache creation rate", model)
		assert.Equal(t, money.MustParseDollars("0.30"), row.CacheReadPerMTok,
			"%s cache read rate", model)
	}

	meta, err := database.GetPricingMeta("_fallback_version")
	require.NoError(t, err)
	assert.Equal(t, pricing.SeedVersion, meta)
}

// TestSeedFallbackPricing_UpgradesExistingDBWithStepFunRow proves the
// supplemental bump reaches databases seeded by the previous binary: a
// DB whose meta holds the prior seed version re-seeds on startup and
// gains the step-5-preview row without a resync.
func TestSeedFallbackPricing_UpgradesExistingDBWithStepFunRow(t *testing.T) {
	t.Parallel()
	database := newTestDB(t)
	require.NoError(t, database.SetPricingMeta("_fallback_version",
		pricing.FallbackVersion+"+supplemental-4"))

	require.NoError(t, pricingrefresh.SeedFallback(database))

	row, err := database.GetModelPricing("step-5-preview")
	require.NoError(t, err)
	require.NotNil(t, row, "step-5-preview must be seeded after the version bump")
	assert.Equal(t, money.MustParseDollars("1.00"), row.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("2.70"), row.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("0.05"), row.CacheReadPerMTok)

	meta, err := database.GetPricingMeta("_fallback_version")
	require.NoError(t, err)
	assert.Equal(t, pricing.SeedVersion, meta)
}

// TestSeedFallbackPricing_DeletesStaleDateAliasRows proves the
// supplemental-v2 upgrade deletes the flat K2.6 rows older binaries
// seeded for the date-ambiguous aliases: an exact-match row would
// otherwise shadow the date-based CanonicalModelForDate pricing path.
func TestSeedFallbackPricing_DeletesStaleDateAliasRows(t *testing.T) {
	t.Parallel()
	database := newTestDB(t)

	// Simulate a DB seeded by the supplemental-v1 binary: meta holds
	// the v1 seed version and the three ambiguous names carry flat
	// K2.6 rows.
	upsertPricingForTest(t, database, []pricing.ModelPricing{
		{
			ModelPattern:     "kimi-for-coding",
			InputPerMTok:     money.MustParseDollars("0.95"),
			OutputPerMTok:    money.MustParseDollars("4.0"),
			CacheReadPerMTok: money.MustParseDollars("0.16"),
		},
		{
			ModelPattern:     "daimon-kimi-code",
			InputPerMTok:     money.MustParseDollars("0.95"),
			OutputPerMTok:    money.MustParseDollars("4.0"),
			CacheReadPerMTok: money.MustParseDollars("0.16"),
		},
		{
			ModelPattern:     "daimon-kimi-messages",
			InputPerMTok:     money.MustParseDollars("0.95"),
			OutputPerMTok:    money.MustParseDollars("4.0"),
			CacheReadPerMTok: money.MustParseDollars("0.16"),
		},
	})
	require.NoError(t, database.SetPricingMeta("_fallback_version",
		pricing.FallbackVersion+"+supplemental-1"))

	require.NoError(t, pricingrefresh.SeedFallback(database))

	for _, model := range pricing.DateAliasedModels() {
		row, err := database.GetModelPricing(model)
		require.NoError(t, err)
		assert.Nil(t, row,
			"stale flat row for date-ambiguous %q must be deleted", model)
	}

	// The new static K3 rows arrive in the same seed.
	for _, model := range []string{"k3", "k3-agent", "kimi-k3", "moonshot/kimi-k3"} {
		row, err := database.GetModelPricing(model)
		require.NoError(t, err)
		require.NotNil(t, row, "supplemental %q must be seeded", model)
		assert.Equal(t, money.MustParseDollars("3.00"), row.InputPerMTok,
			"%s input rate", model)
	}

	meta, err := database.GetPricingMeta("_fallback_version")
	require.NoError(t, err)
	assert.Equal(t, pricing.SeedVersion, meta)
}

// TestSeedFallbackPricing_SkipsWhenSeedVersionCurrent proves the gate
// still protects live (LiteLLM-refreshed) rates: once the stored meta
// matches SeedVersion, the seed is a no-op and must not overwrite rows
// a refresh has since updated.
func TestSeedFallbackPricing_SkipsWhenSeedVersionCurrent(t *testing.T) {
	t.Parallel()
	database := newTestDB(t)
	require.NoError(t, pricingrefresh.SeedFallback(database))

	// Simulate a LiteLLM refresh overwriting the alias with real rates.
	upsertPricingForTest(t, database, []pricing.ModelPricing{{
		ModelPattern:  "kimi-k3",
		InputPerMTok:  money.MustParseDollars("9.9"),
		OutputPerMTok: money.MustParseDollars("99.9"),
	}})

	require.NoError(t, pricingrefresh.SeedFallback(database))

	row, err := database.GetModelPricing("kimi-k3")
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Equal(t, money.MustParseDollars("9.9"), row.InputPerMTok,
		"seed must not overwrite refreshed rates when SeedVersion is current")
	assert.Equal(t, money.MustParseDollars("99.9"), row.OutputPerMTok)
}

// TestSeedFallbackPricing_RefreshOverwritesSupplementals documents that
// supplemental aliases are not pinned: a later LiteLLM upsert replaces
// them if upstream ever lists the real models.
func TestSeedFallbackPricing_RefreshOverwritesSupplementals(t *testing.T) {
	t.Parallel()
	database := newTestDB(t)
	require.NoError(t, pricingrefresh.SeedFallback(database))

	upsertPricingForTest(t, database, []pricing.ModelPricing{{
		ModelPattern:         "kimi-k3",
		InputPerMTok:         money.MustParseDollars("1.5"),
		OutputPerMTok:        money.MustParseDollars("6.0"),
		CacheCreationPerMTok: money.MustParseDollars("0.5"),
		CacheReadPerMTok:     money.MustParseDollars("0.05"),
	}})

	row, err := database.GetModelPricing("kimi-k3")
	require.NoError(t, err)
	require.NotNil(t, row)
	assert.Equal(t, money.MustParseDollars("1.5"), row.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("6.0"), row.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("0.5"), row.CacheCreationPerMTok)
	assert.Equal(t, money.MustParseDollars("0.05"), row.CacheReadPerMTok)
}

// TestSeedFallbackPricing_UpgradesExistingDBWithMuseWonderRow proves
// databases seeded before the Muse Wonder row gain it on startup without a
// resync.
func TestSeedFallbackPricing_UpgradesExistingDBWithMuseWonderRow(t *testing.T) {
	t.Parallel()
	database := newTestDB(t)
	// Recreate a database seeded by the previous supplemental set: current
	// storage format, no Muse Wonder row, and the old seed version.
	require.NoError(t, pricingrefresh.SeedFallback(database))
	require.NoError(t, database.DeleteModelPricing([]string{"muse-wonder-1.0"}))
	require.NoError(t, database.SetPricingMeta("_fallback_version",
		pricing.FallbackVersion+"+supplemental-6"))
	row, err := database.GetModelPricing("muse-wonder-1.0")
	require.NoError(t, err)
	require.Nil(t, row)

	require.NoError(t, pricingrefresh.SeedFallback(database))

	row, err = database.GetModelPricing("muse-wonder-1.0")
	require.NoError(t, err)
	require.NotNil(t, row, "muse-wonder-1.0 must be seeded after the version bump")
	assert.Equal(t, money.MustParseDollars("4.00"), row.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("20.00"), row.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("0.20"), row.CacheReadPerMTok)
}

// TestSeedFallbackPricing_UpgradesExistingDBWithAmazonErgoRow proves
// databases seeded before the Amazon Ergo row gain it on startup without a
// resync.
func TestSeedFallbackPricing_UpgradesExistingDBWithAmazonErgoRow(t *testing.T) {
	t.Parallel()
	database := newTestDB(t)
	require.NoError(t, pricingrefresh.SeedFallback(database))
	require.NoError(t, database.DeleteModelPricing([]string{"amazon/ergo-1.0"}))
	require.NoError(t, database.SetPricingMeta("_fallback_version",
		pricing.FallbackVersion+"+supplemental-7"))
	row, err := database.GetModelPricing("amazon/ergo-1.0")
	require.NoError(t, err)
	require.Nil(t, row)

	require.NoError(t, pricingrefresh.SeedFallback(database))

	row, err = database.GetModelPricing("amazon/ergo-1.0")
	require.NoError(t, err)
	require.NotNil(t, row, "amazon/ergo-1.0 must be seeded after the version bump")
	assert.Equal(t, money.MustParseDollars("1.00"), row.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("3.00"), row.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("1.25"), row.CacheCreationPerMTok)
	assert.Equal(t, money.MustParseDollars("0.03"), row.CacheReadPerMTok)
}
