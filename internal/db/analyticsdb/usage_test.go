package analyticsdb

import (
	"database/sql"
	"encoding/json/jsontext"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/money"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
)

func TestSQLiteActivityReportRowStatusPricingBandRequestScope(t *testing.T) {
	t.Parallel()
	resolver := coretest.PricingBandTestResolver()
	cost, priced, contributes, err := sqliteActivityReportRowStatus(usagedb.DailyUsageScanRow{
		MessageOrdinal: sql.NullInt64{Int64: 1, Valid: true},
		UsageSource:    "usage-event",
		Model:          "banded-model",
		InputTokens:    300_000,
	}, resolver)
	require.NoError(t, err)

	assert.Equal(t, money.Money{Microdollars: 600_000}, cost)
	assert.True(t, priced)
	assert.True(t, contributes)
}

// TestGetDailyUsage_KimiAliasPricing proves Kimi alias pricing end to end on
// SQLite: the date-ambiguous aliases
// (kimi-for-coding, daimon-kimi-code, daimon-kimi-messages) price each
// row by its timestamp — K2.6 rates before the 2026-07-19T00:00:00Z
// UTC cutoff and K3 rates at and after it. The explicit k2d6-agent alias stays
// on K2.6, while static k3/k3-agent rows price flat at K3.
func TestGetDailyUsage_KimiAliasPricing(t *testing.T) {
	pricingpkg.SetConfiguredAliases(map[string]string{"gateway-kimi": "kimi-for-coding"})
	t.Cleanup(func() { pricingpkg.SetConfiguredAliases(nil) })
	d := testDB(t)
	d.SetCustomPricing(map[string]config.CustomModelRate{"gateway-kimi": {PriceAs: "kimi-for-coding"}})
	ctx := t.Context()

	// K2.6 era rates (matching the moonshot/kimi-k2.6 snapshot row) and
	// K3 era rates (matching the static supplemental rows).
	coretest.RequireNoError(t, d.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:     "moonshot/kimi-k2.6",
			InputPerMTok:     money.MustParseDollars("0.95"),
			OutputPerMTok:    money.MustParseDollars("4.0"),
			CacheReadPerMTok: money.MustParseDollars("0.16"),
		},
		{
			ModelPattern:     "kimi-k3",
			InputPerMTok:     money.MustParseDollars("3.00"),
			OutputPerMTok:    money.MustParseDollars("15.00"),
			CacheReadPerMTok: money.MustParseDollars("0.30"),
		},
		{
			ModelPattern:     "k3",
			InputPerMTok:     money.MustParseDollars("3.00"),
			OutputPerMTok:    money.MustParseDollars("15.00"),
			CacheReadPerMTok: money.MustParseDollars("0.30"),
		},
		{
			ModelPattern:     "k3-agent",
			InputPerMTok:     money.MustParseDollars("3.00"),
			OutputPerMTok:    money.MustParseDollars("15.00"),
			CacheReadPerMTok: money.MustParseDollars("0.30"),
		},
	}), "UpsertModelPricing")

	// Token mix per message: 1M input + 100k output + 1M cache read.
	// K2.6 cost: 0.95 + 0.40 + 0.16 = 1.51
	// K3 cost:   3.00 + 1.50 + 0.30 = 4.80
	k26Cost := money.MustParseDollars("1.51")
	k3Cost := money.MustParseDollars("4.80")
	tokenUsage := jsontext.Value(
		`{"input_tokens":1000000,"output_tokens":100000,` +
			`"cache_creation_input_tokens":0,"cache_read_input_tokens":1000000}`)

	tests := []struct {
		name           string
		model          string
		ts             string
		wantCost       money.Money
		wantPriceModel string // key expected in the pricing block
	}{
		{
			name: "gateway before cutoff", model: "gateway-kimi", ts: "2026-07-18T23:59:58Z", wantCost: k26Cost, wantPriceModel: "moonshot/kimi-k2.6",
		},
		{
			name: "gateway at cutoff", model: "gateway-kimi", ts: "2026-07-19T00:00:00Z", wantCost: k3Cost, wantPriceModel: "kimi-k3",
		},
		{
			name:           "kimi-for-coding one second before cutoff",
			model:          "kimi-for-coding",
			ts:             "2026-07-18T23:59:59Z",
			wantCost:       k26Cost,
			wantPriceModel: "moonshot/kimi-k2.6",
		},
		{
			name:           "kimi-for-coding exactly at cutoff",
			model:          "kimi-for-coding",
			ts:             "2026-07-19T00:00:00Z",
			wantCost:       k3Cost,
			wantPriceModel: "kimi-k3",
		},
		{
			name:           "kimi-for-coding after cutoff",
			model:          "kimi-for-coding",
			ts:             "2026-07-20T12:00:00Z",
			wantCost:       k3Cost,
			wantPriceModel: "kimi-k3",
		},
		{
			name:           "daimon-kimi-code before cutoff",
			model:          "daimon-kimi-code",
			ts:             "2026-07-18T12:00:00Z",
			wantCost:       k26Cost,
			wantPriceModel: "moonshot/kimi-k2.6",
		},
		{
			name:           "daimon-kimi-code after cutoff",
			model:          "daimon-kimi-code",
			ts:             "2026-07-20T12:00:00Z",
			wantCost:       k3Cost,
			wantPriceModel: "kimi-k3",
		},
		{
			name:           "daimon-kimi-messages before cutoff",
			model:          "daimon-kimi-messages",
			ts:             "2026-07-18T12:00:00Z",
			wantCost:       k26Cost,
			wantPriceModel: "moonshot/kimi-k2.6",
		},
		{
			name:           "daimon-kimi-messages after cutoff",
			model:          "daimon-kimi-messages",
			ts:             "2026-07-20T12:00:00Z",
			wantCost:       k3Cost,
			wantPriceModel: "kimi-k3",
		},
		{
			name:           "provider-prefixed alias before cutoff",
			model:          "kimi-code/kimi-for-coding",
			ts:             "2026-07-18T12:00:00Z",
			wantCost:       k26Cost,
			wantPriceModel: "moonshot/kimi-k2.6",
		},
		{
			name:           "explicit k2d6-agent stays K2.6 after cutoff",
			model:          "k2d6-agent",
			ts:             "2026-07-20T12:00:00Z",
			wantCost:       k26Cost,
			wantPriceModel: "moonshot/kimi-k2.6",
		},
		{
			name:           "static k3 stays flat before cutoff",
			model:          "k3",
			ts:             "2026-07-18T12:00:00Z",
			wantCost:       k3Cost,
			wantPriceModel: "k3",
		},
		{
			name:           "static k3-agent stays flat after cutoff",
			model:          "k3-agent",
			ts:             "2026-07-20T12:00:00Z",
			wantCost:       k3Cost,
			wantPriceModel: "k3-agent",
		},
	}

	for i, tt := range tests {
		sessionID := "kimi-dates-" + strconv.Itoa(i)
		project := "proj"
		if tt.model == "gateway-kimi" {
			project = "gateway-project"
		}
		coretest.InsertSession(t, d.DB, sessionID, project, func(s *db.Session) {
			s.Agent = "kimi"
			s.StartedAt = new(tt.ts)
		})
		coretest.InsertMessages(t, d.DB, db.Message{
			SessionID:  sessionID,
			Ordinal:    0,
			Role:       "assistant",
			Timestamp:  tt.ts,
			Model:      tt.model,
			TokenUsage: tokenUsage,
		})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			day := tt.ts[:10]
			result, err := d.GetDailyUsage(ctx, usagedb.UsageFilter{
				From:     day,
				To:       day,
				Timezone: "UTC",
				Model:    tt.model,
			})
			coretest.RequireNoError(t, err, "GetDailyUsage")

			assert.Equal(t, tt.wantCost, result.Totals.TotalCost,
				"TotalCost")
			require.NotNil(t, result.Pricing, "pricing block")
			require.Contains(t, result.Pricing.Models, tt.model)
			resolutions := result.Pricing.Models[tt.model].Resolutions
			require.Len(t, resolutions, 1)
			assert.Equal(t, tt.wantPriceModel,
				resolutions[0].PricedModel)
			if tt.wantPriceModel != tt.model {
				assert.NotContains(t, result.Pricing.Models,
					tt.wantPriceModel)
			}
		})
	}
	for i, tc := range tests[:2] {
		session, err := d.GetSessionUsage(ctx, "kimi-dates-"+strconv.Itoa(i), true)
		require.NoError(t, err)
		assert.Equal(t, tc.wantCost, session.Cost)
		q, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: tc.ts[:10], Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		report, err := d.GetActivityReport(ctx, db.AnalyticsFilter{Project: "gateway-project", Timezone: "UTC"}, q)
		require.NoError(t, err)
		assert.Equal(t, tc.wantCost, report.Totals.Cost)
	}
}
