//go:build fts5

package db

import (
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsageDayTotalsOwnerLookupSeeksDates(t *testing.T) {
	database := testDB(t)
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Project: "project"}
	cache := warmJournaledUsage(t, database, filter)
	original := cache.db
	var query string
	var args []any
	recorder := &queryRecordingConnector{base: original.Driver(), dsn: makeDSN(cache.path, false), record: func(q string, values []driver.NamedValue) {
		if strings.HasPrefix(q, "SELECT s.session_id, s.project, s.baked_agent, s.machine, s.baked_started_at") {
			query, args = q, nil
			for _, value := range values {
				args = append(args, value.Value)
			}
		}
	}}
	cache.db = sql.OpenDB(recorder)
	cache.db.SetMaxOpenConns(1)
	defer func() {
		require.NoError(t, cache.db.Close())
		cache.db = original
	}()
	for _, bounds := range []struct{ from, to string }{
		{"2026-08-10", "2026-08-10"},
		{"2026-08-10", ""},
		{"", "2026-08-10"},
	} {
		t.Run(bounds.from+"/"+bounds.to, func(t *testing.T) {
			filter.From, filter.To = bounds.from, bounds.to
			query, args = "", nil
			got, err := database.GetDailyUsage(t.Context(), filter)
			require.NoError(t, err)
			assert.Equal(t, 100, got.Totals.InputTokens)
			conn, err := cache.db.Conn(t.Context())
			require.NoError(t, err)
			defer conn.Close()
			require.NotEmpty(t, query, "Summary must execute owner discovery")
			rows, err := conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
			require.NoError(t, err)
			defer rows.Close()
			plan := strings.Join(explainQueryPlanDetails(t, rows), "\n")
			dateSearch := "local_date>"
			if bounds.from == "" {
				// End-only reads also bound the start to exclude undated usage.
				dateSearch = "local_date>? AND local_date<?"
			}
			assert.Contains(t, plan, "SEARCH r USING COVERING INDEX usage_daily_rollups_window ("+dateSearch)
			assert.Contains(t, plan, "SEARCH e USING COVERING INDEX usage_rollup_exceptions_window ("+dateSearch)
		})
	}
}
