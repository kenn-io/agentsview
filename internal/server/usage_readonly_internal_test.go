package server

import (
	"context"
	"net/http"
	"testing"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

// readOnlyUsageSpy stubs the Store interface and returns
// db.ErrReadOnly from the three usage queries. It lets us
// verify the handlers map the sentinel error to 501 Not
// Implemented without spinning up a real PG instance.
type readOnlyUsageSpy struct {
	archivedb.Store
}

func (readOnlyUsageSpy) GetDailyUsage(
	_ context.Context, _ usagedb.UsageFilter,
) (usagedb.DailyUsageResult, error) {
	return usagedb.DailyUsageResult{}, db.ErrReadOnly
}

func (readOnlyUsageSpy) GetHourlyUsage(
	_ context.Context, _ usagedb.UsageFilter,
) (usagedb.HourlyUsageResult, error) {
	return usagedb.HourlyUsageResult{}, db.ErrReadOnly
}

func (readOnlyUsageSpy) GetPlanUsageSessionCounts(
	_ context.Context, _ usagedb.UsageFilter,
) (usagedb.PlanUsageSessionCounts, error) {
	return usagedb.PlanUsageSessionCounts{}, db.ErrReadOnly
}

func (readOnlyUsageSpy) GetTopSessionsByCost(
	_ context.Context, _ usagedb.UsageFilter, _ int,
) ([]usagedb.TopSessionEntry, error) {
	return nil, db.ErrReadOnly
}

func (readOnlyUsageSpy) GetUsageSessionCounts(
	_ context.Context, _ usagedb.UsageFilter,
) (usagedb.UsageSessionCounts, error) {
	return usagedb.UsageSessionCounts{}, db.ErrReadOnly
}

func (readOnlyUsageSpy) GetUsageMatchingSessionCount(
	_ context.Context, _ usagedb.UsageFilter,
) (int, error) {
	return 0, db.ErrReadOnly
}

// TestUsageHandlers_ReturnNotImplementedOnReadOnlyStore locks
// in the Postgres-backend contract: when the underlying Store
// reports a usage query as unavailable (db.ErrReadOnly), both
// usage HTTP endpoints must surface 501 Not Implemented rather
// than silently returning an empty body, which would look like
// "no usage data" to the user.
func TestUsageHandlers_ReturnNotImplementedOnReadOnlyStore(
	t *testing.T,
) {
	s := newRoutedTestServerWithStore(t, readOnlyUsageSpy{})

	cases := []struct {
		name string
		path string
	}{
		{
			name: "summary",
			path: "/api/v1/usage/summary?" +
				"from=2024-06-01&to=2024-06-03",
		},
		{
			name: "hourly",
			path: "/api/v1/usage/hourly?" +
				"from=2024-06-01&to=2024-06-03",
		},
		{
			name: "top-sessions",
			path: "/api/v1/usage/top-sessions?" +
				"from=2024-06-01&to=2024-06-03",
		},
		{
			name: "pairwise",
			path: "/api/v1/usage/pairwise-comparison?" +
				"from=2024-06-01&to=2024-06-03&left_dimension=model&left_value=claude-sonnet-4-20250514&right_dimension=project&right_value=beta",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := serveGet(t, s, tc.path)
			assertRecorderStatus(t, w, http.StatusNotImplemented)
		})
	}
}
