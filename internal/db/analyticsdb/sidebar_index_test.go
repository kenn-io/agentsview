package analyticsdb

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/listingdb"
)

func TestMetadataQueriesUseCoveringMessageCountIndex(t *testing.T) {
	d := testDB(t)
	for i := range 4 {
		coretest.InsertSession(t, d.DB, fmt.Sprintf("session-%03d", i), fmt.Sprintf("project-%d", i%4))
	}
	_, err := d.Writer().Exec(t.Context(), `ANALYZE`)
	require.NoError(t, err)
	for _, oneShot := range []bool{false, true} {
		for _, automated := range []bool{false, true} {
			t.Run(fmt.Sprintf("oneShot=%t/automated=%t", oneShot, automated), func(t *testing.T) {
				query, args := statsSQL(oneShot, automated, "NULL")
				for _, plan := range []string{
					coretest.QueryPlanDetails(t, d.DB, true, query, args...),
					coretest.QueryPlanDetails(t, d.DB, true, listingdb.ProjectsSQL(oneShot, automated)),
					coretest.QueryPlanDetails(t, d.DB, true, listingdb.AgentsSQL(oneShot, automated)),
				} {
					assert.Contains(t, plan, "USING COVERING INDEX idx_sessions_message_count")
				}
			})
		}
	}
}

func TestProjectListFilters(t *testing.T) {
	d := testDB(t)
	for _, name := range []string{"alpha", "beta", "team,core", "team", "core", "unknown"} {
		coretest.InsertSession(t, d.DB, name, name, func(s *db.Session) { s.StartedAt = new("2026-06-01T12:00:00Z") })
	}
	for _, tc := range []struct {
		include, exclude string
		want             []string
	}{
		{"alpha,beta", "", []string{"alpha", "beta"}},
		{"", "alpha,beta", []string{"team,core", "team", "core", "unknown"}},
		{"", "team,core", []string{"alpha", "beta", "team", "core", "unknown"}},
		{"", "team,core,unknown", []string{"alpha", "beta", "team,core"}},
		{"team,core", "", []string{"team,core"}},
	} {
		filter := db.SessionFilter{Project: tc.include, ExcludeProject: tc.exclude, Limit: 10}
		page, err := listingdb.New(d.DB).ListSessions(t.Context(), filter)
		require.NoError(t, err)
		var ids []string
		for _, s := range page.Sessions {
			ids = append(ids, s.ID)
		}
		assert.ElementsMatch(t, tc.want, ids)
		filter.SidebarTree = true
		filter.IncludeChildren = true
		index, err := listingdb.New(d.DB).GetSidebarSessionIndex(t.Context(), filter)
		require.NoError(t, err)
		ids = nil
		for _, s := range index.Sessions {
			ids = append(ids, s.ID)
		}
		assert.ElementsMatch(t, tc.want, ids)
		if tc.include != "" {
			summary, err := d.GetAnalyticsSummary(t.Context(), db.AnalyticsFilter{From: "2026-06-01", To: "2026-06-01", Timezone: "UTC", Project: tc.include})
			require.NoError(t, err)
			assert.Equal(t, len(tc.want), summary.TotalSessions)
		}
	}
}
