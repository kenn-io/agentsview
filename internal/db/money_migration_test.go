package db

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenLegacyMoneyFailurePreservesPricingBandSchema(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	path := d.Path()
	insertSession(t, d, "invalid-open-money-migration", "project")
	_, err := d.RawWriter().ExecContext(t.Context(), `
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
	_, err := d.RawWriter().ExecContext(t.Context(), `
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
	_, err = d.RawWriter().ExecContext(t.Context(), `
INSERT INTO usage_events (session_id, source, model, cost_usd)
VALUES ('invalid-money-migration', 'provider', 'model', -0.01)`)
	require.NoError(t, err)

	err = MigrateMoneyColumnsLocked(t.Context(), d.Writer())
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
	_, err := d.RawWriter().ExecContext(t.Context(), `
ALTER TABLE usage_events ADD COLUMN cost_usd REAL;
INSERT INTO usage_events (
    session_id, source, model, cost_microdollars, cost_usd, dedup_key
) VALUES (
    'mixed-money-migration', 'provider', 'model', 123, 0.999, 'mixed-money'
)`)
	require.NoError(t, err)

	err = MigrateMoneyColumnsLocked(t.Context(), d.Writer())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "ambiguous money schema for usage_events")
	var cost int64
	require.NoError(t, d.RawWriter().QueryRowContext(t.Context(), `
SELECT cost_microdollars FROM usage_events WHERE dedup_key = 'mixed-money'`,
	).Scan(&cost))
	assert.Equal(t, int64(123), cost)
}

func TestMigrateMoneyColumnsRejectsPartialLegacyColumnSets(t *testing.T) {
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
			_, err := d.RawWriter().ExecContext(t.Context(), tt.alter)
			require.NoError(t, err)

			err = MigrateMoneyColumnsLocked(t.Context(), d.Writer())

			require.Error(t, err)
			assert.Contains(t, err.Error(),
				"ambiguous money schema for "+tt.table)
		})
	}
}

func assertSQLiteMoneyColumn(t *testing.T, d *DB, table, column, wantType string) {
	t.Helper()
	var gotType string
	err := d.RawWriter().QueryRowContext(t.Context(),
		`SELECT type FROM pragma_table_info(?) WHERE name = ?`, table, column,
	).Scan(&gotType)
	require.NoError(t, err)
	assert.Equal(t, wantType, gotType)
}

func assertSQLiteColumnAbsent(t *testing.T, d *DB, table, column string) {
	t.Helper()
	var count int
	require.NoError(t, d.RawWriter().QueryRowContext(t.Context(),
		`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, column,
	).Scan(&count))
	assert.Zero(t, count)
}
