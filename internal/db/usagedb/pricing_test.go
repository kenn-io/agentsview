package usagedb

import (
	"testing"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpsertModelPricingPricingBandsReplacesCompleteSet(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	initial := db.ModelPricing{
		ModelPattern: "banded-model",
		InputPerMTok: money.MustParseDollars("1"),
		Bands: []db.PricingBand{
			{AboveInputTokens: 272_000, InputPerMTok: money.MustParseDollars("4")},
			{AboveInputTokens: 200_000, InputPerMTok: money.MustParseDollars("2")},
		},
	}
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{initial}))

	got, err := d.GetModelPricing("banded-model")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, got.Bands, 2)
	assert.Equal(t, 200_000, got.Bands[0].AboveInputTokens)
	assert.Equal(t, 272_000, got.Bands[1].AboveInputTokens)
	assert.NotEmpty(t, got.Bands[0].UpdatedAt)
	require.NoError(t, d.SetPricingMeta("banded-model", "2000-01-01T00:00:00Z"))

	updated := initial
	updated.Bands = []db.PricingBand{{
		AboveInputTokens: 200_000,
		InputPerMTok:     money.MustParseDollars("3"),
	}}
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{updated}))

	got, err = d.GetModelPricing("banded-model")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, got.Bands, 1)
	assert.Equal(t, 200_000, got.Bands[0].AboveInputTokens)
	assert.Equal(t, money.MustParseDollars("3"), got.Bands[0].InputPerMTok)
	assert.NotEqual(t, "2000-01-01T00:00:00Z", got.UpdatedAt)
	firstRevision := got.UpdatedAt

	removed := initial
	removed.Bands = nil
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{removed}))
	got, err = d.GetModelPricing("banded-model")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Empty(t, got.Bands)
	assert.Greater(t, got.UpdatedAt, firstRevision)
}

func TestFilterChangedModelPricingDetectsPricingBandOnlyChange(t *testing.T) {
	t.Parallel()
	existing := []db.ModelPricing{{
		ModelPattern: "model",
		InputPerMTok: money.MustParseDollars("1"),
		Bands: []db.PricingBand{{
			AboveInputTokens: 200_000,
			InputPerMTok:     money.MustParseDollars("2"),
			UpdatedAt:        "old",
		}},
	}}
	desired := []db.ModelPricing{{
		ModelPattern: "model",
		InputPerMTok: money.MustParseDollars("1"),
		Bands: []db.PricingBand{{
			AboveInputTokens: 200_000,
			InputPerMTok:     money.MustParseDollars("3"),
			UpdatedAt:        "new",
		}},
	}}

	summary, changed := FilterChangedModelPricing(existing, desired)

	assert.Equal(t, PricingChangeSummary{Total: 1, Changed: 1}, summary)
	assert.Equal(t, desired, changed)
}

func TestUpsertModelPricing(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	prices := []db.ModelPricing{
		{
			ModelPattern:         "claude-sonnet-4",
			InputPerMTok:         money.MustParseDollars("3.0"),
			OutputPerMTok:        money.MustParseDollars("15.0"),
			CacheCreationPerMTok: money.MustParseDollars("3.75"),
			CacheReadPerMTok:     money.MustParseDollars("0.30"),
		},
	}

	err := d.UpsertModelPricing(prices)
	require.NoError(t, err, "UpsertModelPricing")

	got, err := d.GetModelPricing("claude-sonnet-4")
	require.NoError(t, err, "GetModelPricing")
	require.NotNil(t, got, "expected pricing")

	assert.Equal(t, "claude-sonnet-4", got.ModelPattern)
	assert.Equal(t, money.MustParseDollars("3.0"), got.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("15.0"), got.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("3.75"), got.CacheCreationPerMTok)
	assert.Equal(t, money.MustParseDollars("0.30"), got.CacheReadPerMTok)
	assert.NotEmpty(t, got.UpdatedAt, "expected UpdatedAt to be set")
}

func TestUpsertModelPricingRoundTrips1hCacheCreationRate(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	prices := []db.ModelPricing{{
		ModelPattern:           "claude-fable-5",
		InputPerMTok:           money.MustParseDollars("10.0"),
		OutputPerMTok:          money.MustParseDollars("50.0"),
		CacheCreationPerMTok:   money.MustParseDollars("12.50"),
		CacheCreation1hPerMTok: money.MustParseDollars("20.0"),
		CacheReadPerMTok:       money.MustParseDollars("1.00"),
		Bands: []db.PricingBand{{
			AboveInputTokens:       200_000,
			InputPerMTok:           money.MustParseDollars("20.0"),
			OutputPerMTok:          money.MustParseDollars("100.0"),
			CacheCreationPerMTok:   money.MustParseDollars("25.0"),
			CacheCreation1hPerMTok: money.MustParseDollars("40.0"),
			CacheReadPerMTok:       money.MustParseDollars("2.00"),
		}},
	}}
	require.NoError(t, d.UpsertModelPricing(prices), "UpsertModelPricing")

	got, err := d.GetModelPricing("claude-fable-5")
	require.NoError(t, err, "GetModelPricing")
	require.NotNil(t, got, "expected pricing")
	assert.Equal(t, money.MustParseDollars("20.0"), got.CacheCreation1hPerMTok)
	require.Len(t, got.Bands, 1)
	assert.Equal(t, money.MustParseDollars("40.0"),
		got.Bands[0].CacheCreation1hPerMTok)
}

func TestFilterChangedModelPricingDetects1hRateOnlyChange(t *testing.T) {
	t.Parallel()
	existing := []db.ModelPricing{{
		ModelPattern:         "model",
		InputPerMTok:         money.MustParseDollars("1"),
		CacheCreationPerMTok: money.MustParseDollars("1.25"),
	}}
	desired := []db.ModelPricing{{
		ModelPattern:           "model",
		InputPerMTok:           money.MustParseDollars("1"),
		CacheCreationPerMTok:   money.MustParseDollars("1.25"),
		CacheCreation1hPerMTok: money.MustParseDollars("2"),
	}}

	summary, changed := FilterChangedModelPricing(existing, desired)

	assert.Equal(t, PricingChangeSummary{Total: 1, Changed: 1}, summary)
	assert.Equal(t, desired, changed)
}

func TestUpsertModelPricingOverwrites(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	initial := []db.ModelPricing{
		{
			ModelPattern:         "claude-opus-4",
			InputPerMTok:         money.MustParseDollars("15.0"),
			OutputPerMTok:        money.MustParseDollars("75.0"),
			CacheCreationPerMTok: money.MustParseDollars("18.75"),
			CacheReadPerMTok:     money.MustParseDollars("1.50"),
		},
	}
	err := d.UpsertModelPricing(initial)
	require.NoError(t, err, "UpsertModelPricing initial")

	updated := []db.ModelPricing{
		{
			ModelPattern:         "claude-opus-4",
			InputPerMTok:         money.MustParseDollars("10.0"),
			OutputPerMTok:        money.MustParseDollars("50.0"),
			CacheCreationPerMTok: money.MustParseDollars("12.50"),
			CacheReadPerMTok:     money.MustParseDollars("1.00"),
		},
	}
	err = d.UpsertModelPricing(updated)
	require.NoError(t, err, "UpsertModelPricing updated")

	got, err := d.GetModelPricing("claude-opus-4")
	require.NoError(t, err, "GetModelPricing after update")
	require.NotNil(t, got, "expected pricing")

	assert.Equal(t, money.MustParseDollars("10.0"), got.InputPerMTok)
	assert.Equal(t, money.MustParseDollars("50.0"), got.OutputPerMTok)
	assert.Equal(t, money.MustParseDollars("12.50"), got.CacheCreationPerMTok)
	assert.Equal(t, money.MustParseDollars("1.00"), got.CacheReadPerMTok)
}

func TestFilterChangedModelPricingIgnoresUpdatedAtOnlyDifferences(t *testing.T) {
	t.Parallel()
	existing := []db.ModelPricing{
		{
			ModelPattern:         "same-model",
			InputPerMTok:         money.MustParseDollars("1"),
			OutputPerMTok:        money.MustParseDollars("2"),
			CacheCreationPerMTok: money.MustParseDollars("3"),
			CacheReadPerMTok:     money.MustParseDollars("4"),
			UpdatedAt:            "old",
		},
		{
			ModelPattern:         "changed-model",
			InputPerMTok:         money.MustParseDollars("1"),
			OutputPerMTok:        money.MustParseDollars("2"),
			CacheCreationPerMTok: money.MustParseDollars("3"),
			CacheReadPerMTok:     money.MustParseDollars("4"),
			UpdatedAt:            "old",
		},
	}
	desired := []db.ModelPricing{
		{
			ModelPattern:         "same-model",
			InputPerMTok:         money.MustParseDollars("1"),
			OutputPerMTok:        money.MustParseDollars("2"),
			CacheCreationPerMTok: money.MustParseDollars("3"),
			CacheReadPerMTok:     money.MustParseDollars("4"),
			UpdatedAt:            "new",
		},
		{
			ModelPattern:         "changed-model",
			InputPerMTok:         money.MustParseDollars("1"),
			OutputPerMTok:        money.MustParseDollars("9"),
			CacheCreationPerMTok: money.MustParseDollars("3"),
			CacheReadPerMTok:     money.MustParseDollars("4"),
			UpdatedAt:            "new",
		},
		{
			ModelPattern:         "missing-model",
			InputPerMTok:         money.MustParseDollars("5"),
			OutputPerMTok:        money.MustParseDollars("6"),
			CacheCreationPerMTok: money.MustParseDollars("7"),
			CacheReadPerMTok:     money.MustParseDollars("8"),
			UpdatedAt:            "new",
		},
	}

	gotSummary, gotRows := FilterChangedModelPricing(existing, desired)

	assert.Equal(t, PricingChangeSummary{
		Total:     3,
		Missing:   1,
		Changed:   1,
		Unchanged: 1,
	}, gotSummary)
	require.Len(t, gotRows, 2)
	assert.Equal(t, "changed-model", gotRows[0].ModelPattern)
	assert.Equal(t, "missing-model", gotRows[1].ModelPattern)
}

func TestPricingMeta(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Initially empty.
	got, err := d.GetPricingMeta("_fallback_version")
	require.NoError(t, err, "GetPricingMeta empty")
	require.Empty(t, got)

	// Set and read back.
	require.NoError(t, d.SetPricingMeta("_fallback_version", "v1"),
		"SetPricingMeta v1")
	got, err = d.GetPricingMeta("_fallback_version")
	require.NoError(t, err, "GetPricingMeta v1")
	require.Equal(t, "v1", got)

	// Update overwrites.
	require.NoError(t, d.SetPricingMeta("_fallback_version", "v2"),
		"SetPricingMeta v2")
	got, err = d.GetPricingMeta("_fallback_version")
	require.NoError(t, err, "GetPricingMeta v2")
	require.Equal(t, "v2", got)

	// Metadata is not a model price.
	prices, err := d.ListModelPricing(t.Context())
	require.NoError(t, err)
	assert.Empty(t, prices)
}

func TestReconcileModelPricing(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern: "minimax/minimax-m3",
			InputPerMTok: money.MustParseDollars("9"),
			Bands: []db.PricingBand{{
				AboveInputTokens: 1000,
				InputPerMTok:     money.MustParseDollars("10"),
			}},
		},
		{ModelPattern: "acme/keep", InputPerMTok: money.MustParseDollars("1")},
	}))

	require.NoError(t, d.ReconcileModelPricing(
		[]db.ModelPricing{
			{
				ModelPattern: "minimax/MiniMax-M3",
				InputPerMTok: money.MustParseDollars("2"),
			},
			// Removed and desired at once: the upsert wins.
			{ModelPattern: "acme/keep", InputPerMTok: money.MustParseDollars("1")},
		},
		[]string{"minimax/minimax-m3", "acme/keep"},
		PricingMeta{Key: "_openrouter_models", Value: `[]`},
	))

	removed, err := d.GetModelPricing("minimax/minimax-m3")
	require.NoError(t, err)
	assert.Nil(t, removed)
	var bands int
	require.NoError(t, d.Reader().QueryRow(t.Context(),
		`SELECT COUNT(*) FROM model_pricing_bands WHERE model_pattern = ?`,
		"minimax/minimax-m3",
	).Scan(&bands))
	assert.Zero(t, bands, "bands of a removed pattern are deleted")
	kept, err := d.GetModelPricing("acme/keep")
	require.NoError(t, err)
	require.NotNil(t, kept)
	assert.Equal(t, money.MustParseDollars("1"), kept.InputPerMTok)
	added, err := d.GetModelPricing("minimax/MiniMax-M3")
	require.NoError(t, err)
	require.NotNil(t, added)
	meta, err := d.GetPricingMeta("_openrouter_models")
	require.NoError(t, err)
	assert.Equal(t, `[]`, meta, "meta written with the rows")

	require.NoError(t, d.ReconcileModelPricing(
		nil, nil, PricingMeta{Key: "_openrouter_models", Value: `["x"]`},
	))
	meta, err = d.GetPricingMeta("_openrouter_models")
	require.NoError(t, err)
	assert.Equal(t, `["x"]`, meta, "meta-only reconcile still writes")
}

func TestPlanModelPricingSync(t *testing.T) {
	model := func(pattern, dollars string) db.ModelPricing {
		return db.ModelPricing{
			ModelPattern: pattern,
			InputPerMTok: money.MustParseDollars(dollars),
		}
	}
	tests := []struct {
		name           string
		existing       []db.ModelPricing
		existingOwned  string
		desired        []db.ModelPricing
		desiredOwned   string
		wantChange     []db.ModelPricing
		wantRemove     []string
		wantOpenRouter string
	}{
		{
			name:           "retired pattern removed and ownership dropped",
			existing:       []db.ModelPricing{model("minimax/minimax-m3", "9")},
			existingOwned:  `["minimax/minimax-m3"]`,
			desired:        []db.ModelPricing{model("minimax/MiniMax-M3", "2")},
			desiredOwned:   `[]`,
			wantChange:     []db.ModelPricing{model("minimax/MiniMax-M3", "2")},
			wantRemove:     []string{"minimax/minimax-m3"},
			wantOpenRouter: `[]`,
		},
		{
			name:           "pattern adopted by a local non-OpenRouter row loses ownership",
			existing:       []db.ModelPricing{model("acme/model", "9")},
			existingOwned:  `["acme/model"]`,
			desired:        []db.ModelPricing{model("acme/model", "9")},
			desiredOwned:   `[]`,
			wantChange:     []db.ModelPricing{},
			wantOpenRouter: `[]`,
		},
		{
			name:           "delisted row another machine owns keeps its ownership",
			existing:       []db.ModelPricing{model("acme/delisted", "9")},
			existingOwned:  `["acme/delisted"]`,
			desired:        []db.ModelPricing{model("acme/local", "1")},
			desiredOwned:   `["acme/local"]`,
			wantChange:     []db.ModelPricing{model("acme/local", "1")},
			wantOpenRouter: `["acme/delisted","acme/local"]`,
		},
		{
			name:          "local OpenRouter row covered by a target row is withheld",
			existing:      []db.ModelPricing{model("acme/Stale-Model", "9")},
			existingOwned: `[]`,
			desired: []db.ModelPricing{
				model("acme/stale-model", "5"),
				model("acme/fresh", "1"),
			},
			desiredOwned:   `["acme/fresh","acme/stale-model"]`,
			wantChange:     []db.ModelPricing{model("acme/fresh", "1")},
			wantOpenRouter: `["acme/fresh"]`,
		},
		{
			name:       "no ownership list anywhere pushes plain rows",
			existing:   []db.ModelPricing{model("acme/model", "9")},
			desired:    []db.ModelPricing{model("other", "1")},
			wantChange: []db.ModelPricing{model("other", "1")},
		},
		{
			name:          "unchanged ownership list is not rewritten",
			existing:      []db.ModelPricing{model("acme/fresh", "1")},
			existingOwned: `["acme/fresh"]`,
			desired:       []db.ModelPricing{model("acme/fresh", "1")},
			desiredOwned:  `["acme/fresh"]`,
			wantChange:    []db.ModelPricing{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := PlanModelPricingSync(
				tt.existing, tt.existingOwned, tt.desired, tt.desiredOwned,
			)
			require.NoError(t, err)
			assert.Equal(t, tt.wantChange, plan.Changed)
			assert.Equal(t, tt.wantRemove, plan.Remove)
			assert.Equal(t, tt.wantOpenRouter, plan.OpenRouterModels)
		})
	}
}

func TestPlanModelPricingSyncRejectsCorruptOwnershipList(t *testing.T) {
	t.Parallel()
	_, err := PlanModelPricingSync(nil, "not json", nil, "")
	require.Error(t, err)
}

func TestGetModelPricingNotFound(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	got, err := d.GetModelPricing("nonexistent-model")
	require.NoError(t, err, "GetModelPricing not found")
	assert.Nil(t, got, "expected nil")
}

func TestInsertMissingModelPricing_DoesNotOverwrite(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Seed an existing row (simulating a LiteLLM rate already present).
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:         "claude-opus-4-6",
		InputPerMTok:         money.MustParseDollars("5.0"),
		OutputPerMTok:        money.MustParseDollars("25.0"),
		CacheCreationPerMTok: money.MustParseDollars("6.25"),
		CacheReadPerMTok:     money.MustParseDollars("0.5"),
	}}), "UpsertModelPricing")

	// Insert-missing with a DIFFERENT rate for the same pattern, plus a
	// brand-new pattern.
	err := d.InsertMissingModelPricing(t.Context(), []db.ModelPricing{
		{ModelPattern: "claude-opus-4-6", InputPerMTok: money.MustParseDollars("999.0"), OutputPerMTok: money.MustParseDollars("999.0")},
		{ModelPattern: "gpt-5.4", InputPerMTok: money.MustParseDollars("2.5"), OutputPerMTok: money.MustParseDollars("15.0")},
	})
	require.NoError(t, err, "InsertMissingModelPricing")

	// Existing row is untouched.
	opus, err := d.GetModelPricing("claude-opus-4-6")
	require.NoError(t, err, "GetModelPricing opus")
	require.NotNil(t, opus)
	assert.Equal(t, money.MustParseDollars("5.0"), opus.InputPerMTok, "opus InputPerMTok not overwritten")
	// New row was inserted.
	gpt, err := d.GetModelPricing("gpt-5.4")
	require.NoError(t, err, "GetModelPricing gpt")
	require.NotNil(t, gpt)
	assert.Equal(t, money.MustParseDollars("2.5"), gpt.InputPerMTok, "gpt-5.4 InputPerMTok inserted")
}

func TestInsertMissingModelPricingDoesNotAttachBandsToExistingFlatModel(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "existing-model",
		InputPerMTok: money.MustParseDollars("1"),
	}}))

	require.NoError(t, d.InsertMissingModelPricing(t.Context(), []db.ModelPricing{
		{
			ModelPattern: "existing-model",
			InputPerMTok: money.MustParseDollars("99"),
			Bands: []db.PricingBand{{
				AboveInputTokens: 200_000,
				InputPerMTok:     money.MustParseDollars("100"),
			}},
		},
		{
			ModelPattern: "new-model",
			InputPerMTok: money.MustParseDollars("2"),
			Bands: []db.PricingBand{{
				AboveInputTokens: 200_000,
				InputPerMTok:     money.MustParseDollars("4"),
			}},
		},
	}))

	existing, err := d.GetModelPricing("existing-model")
	require.NoError(t, err)
	require.NotNil(t, existing)
	assert.Empty(t, existing.Bands)
	added, err := d.GetModelPricing("new-model")
	require.NoError(t, err)
	require.NotNil(t, added)
	require.Len(t, added.Bands, 1)
	assert.Equal(t, money.MustParseDollars("4"), added.Bands[0].InputPerMTok)
}

func TestLoadPricingMapKeepsCustomSourceWhenRatesMatchFallback(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	fallback := db.FallbackRateMap()
	fallbackRates, ok := fallback["gpt-5.5"]
	require.True(t, ok, "expected gpt-5.5 fallback rates")
	d.SetCustomPricing(map[string]config.CustomModelRate{
		"gpt-5.5": {
			InputMicrodollarsPerMTok:         fallbackRates.InputPerMTok.Microdollars,
			OutputMicrodollarsPerMTok:        fallbackRates.OutputPerMTok.Microdollars,
			CacheCreationMicrodollarsPerMTok: fallbackRates.CacheWritePerMTok.Microdollars,
			CacheReadMicrodollarsPerMTok:     fallbackRates.CacheReadPerMTok.Microdollars,
		},
	})

	rows, err := d.LoadPricingMap(ctx)
	require.NoError(t, err, "loadPricingMap")
	resolver := export.NewPricingResolver(rows)
	lookup := resolver.Lookup("gpt-5.5")
	require.True(t, lookup.OK, "lookup custom fallback-rate row")
	assert.Equal(t, export.PricingRowSourceCustom,
		lookup.Rates.Source)
	assert.Empty(t, lookup.Rates.Bands)

	block, err := resolver.BuildBlock()
	require.NoError(t, err)
	assert.Equal(t, "custom+embedded", block.Source)
	assert.Equal(t, 1, block.CustomOverrideCount)
}

func TestDeleteModelPricing(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:  "kimi-for-coding",
			InputPerMTok:  money.MustParseDollars("0.95"),
			OutputPerMTok: money.MustParseDollars("4.0"),
		},
		{
			ModelPattern:  "daimon-kimi-code",
			InputPerMTok:  money.MustParseDollars("0.95"),
			OutputPerMTok: money.MustParseDollars("4.0"),
		},
		{
			ModelPattern:  "claude-opus-4-6",
			InputPerMTok:  money.MustParseDollars("5.0"),
			OutputPerMTok: money.MustParseDollars("25.0"),
		},
	}), "UpsertModelPricing")

	err := d.DeleteModelPricing([]string{"kimi-for-coding", "daimon-kimi-code"})
	require.NoError(t, err, "DeleteModelPricing")

	for _, model := range []string{"kimi-for-coding", "daimon-kimi-code"} {
		row, err := d.GetModelPricing(model)
		require.NoError(t, err, "GetModelPricing %s", model)
		assert.Nil(t, row, "%s must be deleted", model)
	}

	// Untargeted rows survive.
	row, err := d.GetModelPricing("claude-opus-4-6")
	require.NoError(t, err, "GetModelPricing claude-opus-4-6")
	require.NotNil(t, row)
	assert.Equal(t, money.MustParseDollars("5.0"), row.InputPerMTok)

	// Deleting absent patterns and an empty list are no-ops.
	require.NoError(t, d.DeleteModelPricing([]string{"kimi-for-coding"}), "re-delete")
	require.NoError(t, d.DeleteModelPricing(nil), "empty delete")
}

func TestLoadPricingMapTreatsBandOnlyFallbackMismatchAsFetched(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	fallback, ok := db.FallbackRateMap()["gpt-5.5"]
	require.True(t, ok)
	require.NotEmpty(t, fallback.Bands)
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:         "gpt-5.5",
		InputPerMTok:         fallback.InputPerMTok,
		OutputPerMTok:        fallback.OutputPerMTok,
		CacheCreationPerMTok: fallback.CacheWritePerMTok,
		CacheReadPerMTok:     fallback.CacheReadPerMTok,
	}}))

	rows, err := d.LoadPricingMap(t.Context())
	require.NoError(t, err)
	lookup := export.NewPricingResolver(rows).Lookup("gpt-5.5")
	require.True(t, lookup.OK)

	assert.Equal(t, export.PricingRowSourceFetched, lookup.Rates.Source)
	assert.Empty(t, lookup.Rates.Bands)
}
