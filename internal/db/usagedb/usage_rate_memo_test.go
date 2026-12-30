package usagedb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func TestSessionExportRateMemoWindowExpansion(t *testing.T) {
	t.Parallel()
	rows := []export.EffectivePricingRow{
		{
			ModelPattern: "kimi-k2.6",
			Rates: export.ModelRates{
				InputPerMTok:      money.Money{Microdollars: 1_000_000},
				OutputPerMTok:     money.Money{Microdollars: 2_000_000},
				CacheWritePerMTok: money.Money{Microdollars: 1_000_000},
				CacheReadPerMTok:  money.Money{Microdollars: 100_000},
			},
		},
		{
			ModelPattern: "kimi-k3",
			Rates: export.ModelRates{
				InputPerMTok:      money.Money{Microdollars: 4_000_000},
				OutputPerMTok:     money.Money{Microdollars: 8_000_000},
				CacheWritePerMTok: money.Money{Microdollars: 4_000_000},
				CacheReadPerMTok:  money.Money{Microdollars: 400_000},
			},
		},
	}
	digest, err := export.EffectivePricingDigest(rows)
	require.NoError(t, err)
	memo := NewUsageRateMemo(export.NewPricingResolverWithDigest(rows, digest))

	oldRate, err := memo.Resolve("", "kimi-for-coding", "2025-01-10T10:01:00Z")
	require.NoError(t, err)
	newRate, err := memo.Resolve("", "kimi-for-coding", "2026-09-10T10:01:00Z")
	require.NoError(t, err)
	oldAgain, err := memo.Resolve("", "kimi-for-coding", "2025-01-10T10:01:00Z")
	require.NoError(t, err)

	assert.Empty(t, memo.byRawTS, "timestamps within expanded 5-year window must stay in interval cache")
	assert.Len(t, memo.byInterval, 2)
	assert.Equal(t, oldRate.BilledModel, oldAgain.BilledModel)
	assert.NotEqual(t, oldRate.BilledModel, newRate.BilledModel)
}
