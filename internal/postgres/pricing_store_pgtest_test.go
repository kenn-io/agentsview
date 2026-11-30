//go:build pgtest

package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/pricing"
	"go.kenn.io/agentsview/internal/pricingrefresh"
)

func hostedPricingFixture(t *testing.T) (projectionFixture, *HostedStore, *PricingStore) {
	t.Helper()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "priced", "")
	outcome := projectionOutcome("priced transcript")
	outcome.Outcome.Results[0].Result.UsageEvents = append(outcome.Outcome.Results[0].Result.UsageEvents, parser.ParsedUsageEvent{Source: "turn", Model: "k3-agent", InputTokens: 1000000})
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, outcome))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	return f, h, NewPricingStore(h.DB())
}

func hostedPricingCatalog(context.Context) (pricing.Catalog, error) {
	return pricing.Catalog{LiteLLM: []pricing.ModelPricing{
		{ModelPattern: "synthetic-model", InputPerMTok: money.MustParseDollars("2"), OutputPerMTok: money.MustParseDollars("3")},
		{ModelPattern: "gpt-5.5", InputPerMTok: money.MustParseDollars("999")},
	}}, nil
}

func hostedPrice(t *testing.T, store *PricingStore, model string) db.ModelPricing {
	t.Helper()
	rows, err := store.ListModelPricing(t.Context())
	require.NoError(t, err)
	index := slices.IndexFunc(rows, func(row db.ModelPricing) bool { return row.ModelPattern == model })
	require.NotEqual(t, -1, index, model)
	return rows[index]
}

func TestHostedPricingRefreshAndUpgrade(t *testing.T) {
	t.Parallel()
	f, h, store := hostedPricingFixture(t)
	require.NoError(t, pricingrefresh.RefreshStore(t.Context(), store, hostedPricingCatalog))
	usage, err := h.GetSessionUsage(t.Context(), "codex:portable", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	require.True(t, usage.HasCost)
	assert.Equal(t, int64(3000043), usage.Cost.Microdollars)
	assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "gpt-5.5").InputPerMTok)

	failed := func(context.Context) (pricing.Catalog, error) {
		return pricing.Catalog{}, errors.New("catalog unavailable")
	}
	require.ErrorContains(t, pricingrefresh.RefreshStore(t.Context(), store, failed), "catalog unavailable")
	assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "gpt-5.5").InputPerMTok)

	_, err = f.runtime.ExecContext(t.Context(), `UPDATE model_pricing SET input_microdollars_per_mtok=$1 WHERE model_pattern='k3-agent'`, money.MustParseDollars("999"))
	require.NoError(t, err)
	require.NoError(t, store.SetPricingMetaContext(t.Context(), "_fallback_version", "old"))
	require.NoError(t, pricingrefresh.RefreshStore(t.Context(), store, hostedPricingCatalog))
	assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "k3-agent").InputPerMTok)
	assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "gpt-5.5").InputPerMTok)

	require.NoError(t, store.SetPricingMetaContext(t.Context(), "_fallback_version", "old"))
	require.ErrorContains(t, pricingrefresh.RefreshStore(t.Context(), store, failed), "catalog unavailable")
	assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "gpt-5.5").InputPerMTok)
}

func TestHostedPricingPreservesFetchedGenAI(t *testing.T) {
	t.Parallel()
	_, h, store := hostedPricingFixture(t)
	doc := db.GenAIPricingDocument{Version: "v2", Source: db.GenAIPricingSourceFetched, SourceRef: "test", Data: []byte(`[]`)}
	require.NoError(t, store.UpsertGenAIPricing(t.Context(), doc))
	err := pricingrefresh.RefreshStore(t.Context(), store, func(context.Context) (pricing.Catalog, error) { return pricing.Catalog{}, errors.New("offline") })
	require.ErrorContains(t, err, "offline")
	var data []byte
	var source string
	require.NoError(t, h.DB().QueryRowContext(t.Context(), `SELECT data_json,source FROM genai_pricing WHERE singleton=1`).Scan(&data, &source))
	assert.Equal(t, doc.Data, data)
	assert.Equal(t, doc.Source, source)
}

func TestHostedPricingGrantFailureKeepsSavedPrices(t *testing.T) {
	t.Parallel()
	f, h, store := hostedPricingFixture(t)
	require.NoError(t, pricingrefresh.RefreshStore(t.Context(), store, hostedPricingCatalog))
	_, err := f.admin.ExecContext(t.Context(), `REVOKE INSERT, UPDATE, DELETE ON "`+f.schema+`".model_pricing FROM "`+f.role+`"`)
	require.NoError(t, err)
	require.NoError(t, store.SetPricingMetaContext(t.Context(), "_fallback_version", "old"))
	require.Error(t, pricingrefresh.RefreshStore(t.Context(), store, hostedPricingCatalog))
	assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "gpt-5.5").InputPerMTok)
	_, err = f.admin.ExecContext(t.Context(), `REVOKE SELECT ON "`+f.schema+`".pricing_meta FROM "`+f.role+`"`)
	require.NoError(t, err)
	usage, err := h.GetSessionUsage(t.Context(), "codex:portable", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.True(t, usage.HasCost)
}

func TestHostedPricingRejectsUnsupportedStorageVersion(t *testing.T) {
	for _, version := range []string{"999", "future"} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			_, h, store := hostedPricingFixture(t)
			require.NoError(t, pricingrefresh.RefreshStore(t.Context(), store, hostedPricingCatalog))
			require.NoError(t, store.SetPricingMetaContext(t.Context(), "_pricing_storage_version", version))
			require.NoError(t, store.SetPricingMetaContext(t.Context(), "_fallback_version", "older"))
			var before, after []byte
			require.NoError(t, h.DB().QueryRowContext(t.Context(), `SELECT data_json FROM genai_pricing WHERE singleton=1`).Scan(&before))
			calls := 0
			err := pricingrefresh.RefreshStore(t.Context(), store, func(context.Context) (pricing.Catalog, error) { calls++; return hostedPricingCatalog(t.Context()) })
			require.ErrorContains(t, err, "unsupported pricing storage version")
			assert.Zero(t, calls)
			assert.Equal(t, money.MustParseDollars("999"), hostedPrice(t, store, "gpt-5.5").InputPerMTok)
			stored, err := store.GetPricingMetaContext(t.Context(), "_pricing_storage_version")
			require.NoError(t, err)
			assert.Equal(t, version, stored)
			require.NoError(t, h.DB().QueryRowContext(t.Context(), `SELECT data_json FROM genai_pricing WHERE singleton=1`).Scan(&after))
			assert.Equal(t, before, after)
		})
	}
}
