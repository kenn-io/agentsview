package usagedb

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/money"
)

func TestAccountUsageAgentMigrationPreservesCursorRows(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := New(coretest.OpenUnmanaged(t, path, "migration"))
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	event := db.CursorUsageEvent{OccurredAt: "2026-11-04T13:00:00Z", Model: "model-a", InputTokens: 12, DedupKey: "cursor:item"}
	require.NoError(t, d.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{event}))
	_, err := d.RawWriter().ExecContext(t.Context(), "ALTER TABLE cursor_usage_events DROP COLUMN conversation_id")
	require.NoError(t, err)
	require.NoError(t, d.Close())
	_, err = db.OpenReadOnly(t.Context(), path)
	require.ErrorContains(t, err, "cursor_usage_events.conversation_id")
	assert.True(t, db.IsSchemaUpgradeRequired(err))
	coretest.ExecRawSQLite(t, path, "DROP INDEX idx_cursor_usage_events_account_time; ALTER TABLE cursor_usage_events DROP COLUMN agent")
	_, err = db.OpenReadOnly(t.Context(), path)
	require.Error(t, err)
	assert.True(t, db.IsSchemaUpgradeRequired(err))
	migratedCore, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	migrated := New(migratedCore)
	t.Cleanup(func() { require.NoError(t, migrated.Close()) })
	rows, err := migrated.GetCursorUsageEvents(t.Context(), 0)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "cursor", rows[0].Agent)
	assert.Equal(t, event.OccurredAt, rows[0].OccurredAt)
	assert.Equal(t, event.Model, rows[0].Model)
	assert.Equal(t, event.DedupKey, rows[0].DedupKey)
	assert.Equal(t, 12, rows[0].InputTokens)
	var conversation string
	require.NoError(t, migrated.Reader().QueryRowContext(t.Context(), `SELECT conversation_id FROM cursor_usage_events`).Scan(&conversation))
	assert.Empty(t, conversation)
}

func TestAccountUsageUsesBaseRatesForCacheSavings(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern: "billing-banded", InputPerMTok: money.MustParseDollars("10"),
		CacheCreationPerMTok: money.MustParseDollars("12"), CacheReadPerMTok: money.MustParseDollars("1"),
		Bands: []db.PricingBand{{
			AboveInputTokens: 200_000, InputPerMTok: money.MustParseDollars("20"),
			CacheCreationPerMTok: money.MustParseDollars("24"), CacheReadPerMTok: money.MustParseDollars("2"),
		}},
	}}))
	require.NoError(t, d.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{
		Agent: "grok", OccurredAt: "2026-11-04T13:00:00Z", Model: "billing-banded",
		InputTokens: 300_000, CacheWriteTokens: 100_000, CacheReadTokens: 400_000, DedupKey: "xai:banded",
	}}))
	filter := UsageFilter{From: "2026-11-04", To: "2026-11-04", Timezone: "UTC", Agent: "grok"}
	got, err := d.GetDailyUsage(t.Context(), filter)
	require.NoError(t, err)
	assert.Zero(t, got.Totals.TotalCost.Microdollars)
	assert.Equal(t, money.MustParseDollars("3.40"), got.Totals.CacheSavings)
	live, err := d.GetDailyUsageLegacy(t.Context(), filter)
	require.NoError(t, err)
	assert.Equal(t, live.Totals, got.Totals)
}

// A mirror holding rows up to MaxCursorUsageEventID has nothing left to load.
func TestMaxCursorUsageEventIDIsTheLoadHighWater(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	empty, err := d.MaxCursorUsageEventID(ctx)
	require.NoError(t, err)
	assert.Zero(t, empty)

	require.NoError(t, d.InsertCursorUsageEvents(ctx, []db.CursorUsageEvent{
		{OccurredAt: "2026-11-05T00:30:00Z", Model: "m", InputTokens: 1, DedupKey: "cursor:late"},
		{OccurredAt: "2026-11-04T13:00:00Z", Model: "m", InputTokens: 2, DedupKey: "cursor:early"},
	}))
	highWater, err := d.MaxCursorUsageEventID(ctx)
	require.NoError(t, err)
	all, err := d.GetCursorUsageEvents(ctx, 0)
	require.NoError(t, err)
	require.Len(t, all, 2)
	assert.Equal(t, max(all[0].ID, all[1].ID), highWater)
	rest, err := d.GetCursorUsageEvents(ctx, highWater)
	require.NoError(t, err)
	assert.Empty(t, rest)
}
