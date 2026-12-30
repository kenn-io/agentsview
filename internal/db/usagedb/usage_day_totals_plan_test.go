//go:build fts5

package usagedb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// Record the executed SQL and bindings without requiring SQLite trace support.
type usagePlanConnector struct {
	base           driver.Driver
	dsn            string
	queries        []recordedPlanQuery
	dailyRollupOps int
	foreignQueries int
}

type recordedPlanQuery struct {
	sql  string
	args []any
}

func (c *usagePlanConnector) Driver() driver.Driver { return c.base }

func (c *usagePlanConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &usagePlanConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), recorder: c}, nil
}

type usagePlanConn struct {
	*sqlite3.SQLiteConn
	recorder *usagePlanConnector
}

func (c *usagePlanConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "source_pricing <>") {
		c.recorder.foreignQueries++
	}
	if strings.HasPrefix(query, "SELECT i.session_id, r.local_date") {
		c.recorder.dailyRollupOps++
	}
	if strings.HasPrefix(query, "SELECT s.id, s.session_id, s.project, s.baked_agent, s.machine, s.baked_started_at") {
		recorded := recordedPlanQuery{sql: query}
		for _, arg := range args {
			recorded.args = append(recorded.args, arg.Value)
		}
		c.recorder.queries = append(c.recorder.queries, recorded)
	}
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

func TestUsageDayTotalsOwnerLookupSeeksDates(t *testing.T) {
	database := testDB(t)
	// Keep background rebuilds from using the cache while the test replaces its reader to record queries.
	database.SetUsageCacheNotificationWork(func() (func(), bool) { return nil, false })
	seedJournaledUsage(t, database, "session")
	filter := UsageFilter{From: "2026-08-10", To: "2026-08-10", Timezone: "UTC", Project: "project"}
	cache := warmJournaledUsage(t, database, filter)
	original := cache.DB
	recorder := &usagePlanConnector{base: original.Driver(), dsn: db.MakeDSN(cache.path, false)}
	cache.DB = sql.OpenDB(recorder)
	cache.DB.SetMaxOpenConns(1)
	defer func() {
		require.NoError(t, cache.DB.Close())
		cache.DB = original
	}()
	for _, bounds := range []struct{ from, to string }{
		{"2026-08-10", "2026-08-10"},
		{"2026-08-10", ""},
		{"", "2026-08-10"},
	} {
		t.Run(bounds.from+"/"+bounds.to, func(t *testing.T) {
			filter.From, filter.To = bounds.from, bounds.to
			recorder.queries = nil
			recorder.dailyRollupOps = 0
			got, err := database.GetDailyUsage(t.Context(), filter)
			require.NoError(t, err)
			assert.Equal(t, 100, got.Totals.InputTokens)
			assert.Zero(t, recorder.dailyRollupOps, "Summary with no authoritative installs must skip reading usage_daily_rollups")
			conn, err := cache.DB.Conn(t.Context())
			require.NoError(t, err)
			defer conn.Close()
			require.Len(t, recorder.queries, 2, "Summary must execute authoritative and exception owner discovery")
			var plans []string
			for _, q := range recorder.queries {
				func() {
					rows, err := conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+q.sql, q.args...)
					require.NoError(t, err)
					defer rows.Close()
					plans = append(plans, strings.Join(coretest.ExplainQueryPlanDetails(t, rows), "\n"))
				}()
			}
			dateSearch := "local_date>"
			if bounds.from == "" {
				// End-only reads also bound the start to exclude undated usage.
				dateSearch = "local_date>? AND local_date<?"
			}
			assert.Contains(t, plans[0], "usage_rollup_installs_authoritative")
			assert.NotContains(t, plans[0], "usage_daily_rollups_window")
			assert.Contains(t, plans[1], "SEARCH e USING COVERING INDEX usage_rollup_exceptions_window ("+dateSearch)
		})
	}
}
