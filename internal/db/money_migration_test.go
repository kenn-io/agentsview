package db

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
)

func TestMigrateMoneyColumnsConvertsLegacyFloatsTransactionally(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	legacyDDL := `
DROP TABLE usage_events;
DROP TABLE cursor_usage_events;
DROP TABLE model_pricing;
CREATE TABLE usage_events (
 id INTEGER PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 message_ordinal INTEGER, source TEXT NOT NULL, model TEXT NOT NULL,
 input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
 cache_creation_input_tokens INTEGER NOT NULL DEFAULT 0,
 cache_read_input_tokens INTEGER NOT NULL DEFAULT 0, reasoning_tokens INTEGER NOT NULL DEFAULT 0,
 cost_usd REAL, cost_status TEXT NOT NULL DEFAULT '', cost_source TEXT NOT NULL DEFAULT '',
 occurred_at TEXT, dedup_key TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX idx_usage_events_dedup ON usage_events(session_id, source, dedup_key) WHERE dedup_key != '';
CREATE INDEX idx_usage_events_session ON usage_events(session_id);
CREATE INDEX idx_usage_events_occurred ON usage_events(occurred_at);
CREATE TABLE cursor_usage_events (
 id INTEGER PRIMARY KEY, occurred_at TEXT NOT NULL, model TEXT NOT NULL, kind TEXT NOT NULL DEFAULT '',
 input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
 cache_write_tokens INTEGER NOT NULL DEFAULT 0, cache_read_tokens INTEGER NOT NULL DEFAULT 0,
 charged_cents REAL NOT NULL DEFAULT 0, cursor_token_fee REAL NOT NULL DEFAULT 0,
 user_id TEXT NOT NULL DEFAULT '', user_email TEXT NOT NULL DEFAULT '', is_headless INTEGER NOT NULL DEFAULT 0,
 dedup_key TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX idx_cursor_usage_events_dedup ON cursor_usage_events(dedup_key) WHERE dedup_key != '';
CREATE INDEX idx_cursor_usage_events_occurred ON cursor_usage_events(occurred_at);
CREATE INDEX idx_cursor_usage_events_model ON cursor_usage_events(model);
CREATE TABLE model_pricing (
 model_pattern TEXT PRIMARY KEY, input_per_mtok REAL NOT NULL DEFAULT 0,
 output_per_mtok REAL NOT NULL DEFAULT 0, cache_creation_per_mtok REAL NOT NULL DEFAULT 0,
 cache_read_per_mtok REAL NOT NULL DEFAULT 0, updated_at TEXT NOT NULL
);`
	_, err := d.rawWriter().ExecContext(t.Context(), legacyDDL)
	require.NoError(t, err)

	insertSession(t, d, "money-migration", "project")
	_, err = d.rawWriter().ExecContext(t.Context(), `
INSERT INTO usage_events (id, session_id, source, model, cost_usd, dedup_key)
VALUES (41, 'money-migration', 'provider', 'model', 0.0123456, 'usage-key'),
       (42, 'money-migration', 'provider', 'model', NULL, 'usage-null'),
       (43, 'money-migration', 'provider', 'model', 0.0000005, 'usage-half');
INSERT INTO cursor_usage_events (id, occurred_at, model, charged_cents, cursor_token_fee, dedup_key)
VALUES (51, '2026-07-21T12:00:00Z', 'model', 15.66, 3.32,
        '720d8f006c8bba8791ff4da76e520f1e7de38ffea7549e728fa351412187ba82'),
       (52, '2026-07-21T12:01:00Z', 'model', 15.66001, 3.32001,
        'legacy-fractional-cent-key');
INSERT INTO model_pricing (model_pattern, input_per_mtok, output_per_mtok, cache_creation_per_mtok, cache_read_per_mtok, updated_at)
VALUES ('model', 3, 15, 3.75, 0.3, '2026-07-21T12:00:00Z');`)
	require.NoError(t, err)

	require.NoError(t, migrateMoneyColumnsLocked(t.Context(), d.getWriter()))
	// Normal startup applies forward column migrations after the legacy money
	// table rebuild. Account inserts below require that final schema.
	require.NoError(t, applySchemaColumnMigrations(t.Context(), d.getWriter(), nil))

	assertSQLiteMoneyColumn(t, d, "usage_events", "cost_microdollars", "INTEGER")
	assertSQLiteMoneyColumn(t, d, "cursor_usage_events", "charged_microdollars", "INTEGER")
	assertSQLiteMoneyColumn(t, d, "model_pricing", "input_microdollars_per_mtok", "INTEGER")
	assertSQLiteColumnAbsent(t, d, "usage_events", "cost_usd")
	assertSQLiteColumnAbsent(t, d, "cursor_usage_events", "charged_cents")
	assertSQLiteColumnAbsent(t, d, "model_pricing", "input_per_mtok")

	var usageID, usageCost int64
	require.NoError(t, d.rawWriter().QueryRowContext(t.Context(),
		`SELECT id, cost_microdollars FROM usage_events WHERE dedup_key = 'usage-key'`,
	).Scan(&usageID, &usageCost))
	assert.Equal(t, int64(41), usageID)
	assert.Equal(t, int64(12_346), usageCost)
	var halfCost int64
	require.NoError(t, d.rawWriter().QueryRowContext(t.Context(),
		`SELECT cost_microdollars FROM usage_events WHERE dedup_key = 'usage-half'`,
	).Scan(&halfCost))
	assert.Equal(t, int64(1), halfCost)
	var nullCount int
	require.NoError(t, d.rawWriter().QueryRowContext(t.Context(),
		`SELECT count(*) FROM usage_events WHERE id = 42 AND cost_microdollars IS NULL`,
	).Scan(&nullCount))
	assert.Equal(t, 1, nullCount)

	var cursorID, charged, fee int64
	require.NoError(t, d.rawWriter().QueryRowContext(t.Context(), `
SELECT id, charged_microdollars, cursor_token_fee_microdollars
FROM cursor_usage_events
WHERE dedup_key = '720d8f006c8bba8791ff4da76e520f1e7de38ffea7549e728fa351412187ba82'`,
	).Scan(&cursorID, &charged, &fee))
	assert.Equal(t, int64(51), cursorID)
	assert.Equal(t, int64(156_600), charged)
	assert.Equal(t, int64(33_200), fee)

	require.NoError(t, d.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{{
		OccurredAt:     "2026-07-21T12:00:00Z",
		Model:          "model",
		Charged:        money.MustParseDollars("0.1566"),
		CursorTokenFee: money.MustParseDollars("0.0332"),
	}}))
	fractionalCharged, err := money.ParseCents("15.66001")
	require.NoError(t, err)
	fractionalFee, err := money.ParseCents("3.32001")
	require.NoError(t, err)
	require.NoError(t, d.InsertCursorUsageEvents(t.Context(), []CursorUsageEvent{{
		OccurredAt:     "2026-07-21T12:01:00Z",
		Model:          "model",
		Charged:        fractionalCharged,
		CursorTokenFee: fractionalFee,
	}}))
	var cursorCount int
	require.NoError(t, d.rawWriter().QueryRowContext(t.Context(),
		`SELECT count(*) FROM cursor_usage_events`,
	).Scan(&cursorCount))
	assert.Equal(t, 2, cursorCount,
		"refetched migrated events must deduplicate after cent quantization")

	var input, output, creation, read int64
	require.NoError(t, d.rawWriter().QueryRowContext(t.Context(), `
SELECT input_microdollars_per_mtok, output_microdollars_per_mtok,
       cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok
FROM model_pricing WHERE model_pattern = 'model'`,
	).Scan(&input, &output, &creation, &read))
	assert.Equal(t, int64(3_000_000), input)
	assert.Equal(t, int64(15_000_000), output)
	assert.Equal(t, int64(3_750_000), creation)
	assert.Equal(t, int64(300_000), read)

	// The migration is one-way and idempotent once the legacy columns are gone.
	require.NoError(t, migrateMoneyColumnsLocked(t.Context(), d.getWriter()))
}

func TestOpenLegacyMoneySchemaCreatesUsablePricingBands(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	path := d.Path()
	_, err := d.rawWriter().ExecContext(t.Context(), `
DROP TABLE model_pricing_bands;
DROP TABLE model_pricing;
CREATE TABLE model_pricing (
 model_pattern TEXT PRIMARY KEY, input_per_mtok REAL NOT NULL DEFAULT 0,
 output_per_mtok REAL NOT NULL DEFAULT 0,
 cache_creation_per_mtok REAL NOT NULL DEFAULT 0,
 cache_read_per_mtok REAL NOT NULL DEFAULT 0, updated_at TEXT NOT NULL
);
INSERT INTO model_pricing (
 model_pattern, input_per_mtok, output_per_mtok,
 cache_creation_per_mtok, cache_read_per_mtok, updated_at
) VALUES ('legacy-model', 1, 2, 0.5, 0.1, '2026-07-29T12:00:00Z');`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	reopened, err := Open(t.Context(), path)
	require.NoError(t, err)
	defer reopened.Close()
	require.NoError(t, reopened.UpsertModelPricing([]ModelPricing{{
		ModelPattern:         "legacy-model",
		InputPerMTok:         money.MustParseDollars("1"),
		OutputPerMTok:        money.MustParseDollars("2"),
		CacheCreationPerMTok: money.MustParseDollars("0.5"),
		CacheReadPerMTok:     money.MustParseDollars("0.1"),
		Bands: []PricingBand{{
			AboveInputTokens:     200_000,
			InputPerMTok:         money.MustParseDollars("2"),
			OutputPerMTok:        money.MustParseDollars("3"),
			CacheCreationPerMTok: money.MustParseDollars("1"),
			CacheReadPerMTok:     money.MustParseDollars("0.2"),
		}},
	}}))

	prices, err := reopened.ListModelPricing(t.Context())
	require.NoError(t, err)
	require.Len(t, prices, 1)
	require.Len(t, prices[0].Bands, 1)
	assert.Equal(t, 200_000, prices[0].Bands[0].AboveInputTokens)
}

func TestOpenLegacyMoneyFailurePreservesPricingBandSchema(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	path := d.Path()
	insertSession(t, d, "invalid-open-money-migration", "project")
	_, err := d.rawWriter().ExecContext(t.Context(), `
DROP TABLE model_pricing_bands;
DROP TABLE model_pricing;
CREATE TABLE model_pricing (
 model_pattern TEXT PRIMARY KEY, input_per_mtok REAL NOT NULL DEFAULT 0,
 output_per_mtok REAL NOT NULL DEFAULT 0,
 cache_creation_per_mtok REAL NOT NULL DEFAULT 0,
 cache_read_per_mtok REAL NOT NULL DEFAULT 0, updated_at TEXT NOT NULL
);
INSERT INTO model_pricing (
 model_pattern, input_per_mtok, output_per_mtok,
 cache_creation_per_mtok, cache_read_per_mtok, updated_at
) VALUES ('legacy-model', 1, 2, 0.5, 0.1, '2026-07-29T12:00:00Z');
DROP TABLE usage_events;
CREATE TABLE usage_events (
 id INTEGER PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 message_ordinal INTEGER, source TEXT NOT NULL, model TEXT NOT NULL,
 input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
 cache_creation_input_tokens INTEGER NOT NULL DEFAULT 0,
 cache_read_input_tokens INTEGER NOT NULL DEFAULT 0, reasoning_tokens INTEGER NOT NULL DEFAULT 0,
 cost_usd REAL, cost_status TEXT NOT NULL DEFAULT '', cost_source TEXT NOT NULL DEFAULT '',
 occurred_at TEXT, dedup_key TEXT NOT NULL DEFAULT ''
);
INSERT INTO usage_events (session_id, source, model, cost_usd)
VALUES ('invalid-open-money-migration', 'provider', 'model', -0.01);`)
	require.NoError(t, err)
	require.NoError(t, d.Close())

	reopened, err := Open(t.Context(), path)
	require.Error(t, err)
	if reopened != nil {
		require.NoError(t, reopened.Close())
	}

	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer raw.Close()
	var bandTableCount int
	require.NoError(t, raw.QueryRowContext(t.Context(), `
SELECT COUNT(*) FROM sqlite_master
WHERE type = 'table' AND name = 'model_pricing_bands'`).Scan(&bandTableCount))
	assert.Equal(t, 1, bandTableCount)
	var legacyPrice float64
	require.NoError(t, raw.QueryRowContext(t.Context(), `
SELECT input_per_mtok FROM model_pricing WHERE model_pattern = 'legacy-model'`,
	).Scan(&legacyPrice))
	assert.InDelta(t, 1.0, legacyPrice, 0)
}

func TestMigrateMoneyColumnsRejectsInvalidLegacyValueWithoutChangingSchema(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	_, err := d.rawWriter().ExecContext(t.Context(), `
DROP TABLE usage_events;
CREATE TABLE usage_events (
 id INTEGER PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
 message_ordinal INTEGER, source TEXT NOT NULL, model TEXT NOT NULL,
 input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
 cache_creation_input_tokens INTEGER NOT NULL DEFAULT 0,
 cache_read_input_tokens INTEGER NOT NULL DEFAULT 0, reasoning_tokens INTEGER NOT NULL DEFAULT 0,
 cost_usd REAL, cost_status TEXT NOT NULL DEFAULT '', cost_source TEXT NOT NULL DEFAULT '',
 occurred_at TEXT, dedup_key TEXT NOT NULL DEFAULT ''
);`)
	require.NoError(t, err)
	insertSession(t, d, "invalid-money-migration", "project")
	_, err = d.rawWriter().ExecContext(t.Context(), `
INSERT INTO usage_events (session_id, source, model, cost_usd)
VALUES ('invalid-money-migration', 'provider', 'model', -0.01)`)
	require.NoError(t, err)

	err = migrateMoneyColumnsLocked(t.Context(), d.getWriter())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "usage_events.cost_usd")
	assertSQLiteMoneyColumn(t, d, "usage_events", "cost_usd", "REAL")
	assertSQLiteColumnAbsent(t, d, "usage_events", "cost_microdollars")
}

func TestMigrateMoneyColumnsRejectsMixedSchemaWithoutDiscardingMicrodollars(
	t *testing.T,
) {
	d := testDB(t)
	insertSession(t, d, "mixed-money-migration", "project")
	_, err := d.rawWriter().ExecContext(t.Context(), `
ALTER TABLE usage_events ADD COLUMN cost_usd REAL;
INSERT INTO usage_events (
    session_id, source, model, cost_microdollars, cost_usd, dedup_key
) VALUES (
    'mixed-money-migration', 'provider', 'model', 123, 0.999, 'mixed-money'
)`)
	require.NoError(t, err)

	err = migrateMoneyColumnsLocked(t.Context(), d.getWriter())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "ambiguous money schema for usage_events")
	var cost int64
	require.NoError(t, d.rawWriter().QueryRowContext(t.Context(), `
SELECT cost_microdollars FROM usage_events WHERE dedup_key = 'mixed-money'`,
	).Scan(&cost))
	assert.Equal(t, int64(123), cost)
}

func TestMigrateMoneyColumnsRejectsPartialLegacyColumnSets(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		table string
		alter string
	}{
		{
			name:  "cursor usage",
			table: "cursor_usage_events",
			alter: "ALTER TABLE cursor_usage_events ADD COLUMN charged_cents REAL",
		},
		{
			name:  "model pricing",
			table: "model_pricing",
			alter: "ALTER TABLE model_pricing ADD COLUMN input_per_mtok REAL",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			_, err := d.rawWriter().ExecContext(t.Context(), tt.alter)
			require.NoError(t, err)

			err = migrateMoneyColumnsLocked(t.Context(), d.getWriter())

			require.Error(t, err)
			assert.Contains(t, err.Error(),
				"ambiguous money schema for "+tt.table)
		})
	}
}

func assertSQLiteMoneyColumn(t *testing.T, d *DB, table, column, wantType string) {
	t.Helper()
	var gotType string
	err := d.rawWriter().QueryRowContext(t.Context(),
		`SELECT type FROM pragma_table_info(?) WHERE name = ?`, table, column,
	).Scan(&gotType)
	require.NoError(t, err)
	assert.Equal(t, wantType, gotType)
}

func assertSQLiteColumnAbsent(t *testing.T, d *DB, table, column string) {
	t.Helper()
	var count int
	require.NoError(t, d.rawWriter().QueryRowContext(t.Context(),
		`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, column,
	).Scan(&count))
	assert.Zero(t, count)
}
