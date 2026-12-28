package listingdb

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func TestSessionExclusionCountsSelectiveProject(t *testing.T) {
	d := testDB(t)
	for _, tc := range []struct {
		name   string
		filter db.SessionFilter
		counts int
	}{
		{"defaults", db.SessionFilter{}, 3},
		{"label", db.SessionFilter{Labels: []string{"selected"}}, 1},
		{"pull request", db.SessionFilter{PR: db.PRFilter{Repository: "example/project", Number: 1}}, 1},
		{"explicit IDs", db.SessionFilter{IDs: []string{"selected"}, IDsExact: true}, 1},
		{"label explicit one-shot", db.SessionFilter{Labels: []string{"selected"}, OneShotFilterSet: true}, 2},
		{"explicit IDs automated", db.SessionFilter{IDs: []string{"selected"}, IDsExact: true, AutomatedFilterSet: true}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.filter
			f.Project, f.ExcludeOneShot, f.ExcludeAutomated = "selected", true, true
			query, args := BuildSessionExclusionCountsSQL(f, db.SQLiteQueryDialect())
			rows, err := d.Reader().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
			require.NoError(t, err)
			defer rows.Close()
			var plan []string
			counts := 0
			for rows.Next() {
				var id, parent, unused int
				var detail string
				require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
				plan = append(plan, detail)
				if strings.HasPrefix(detail, "SEARCH sessions ") {
					counts++
				}
			}
			require.NoError(t, rows.Err())
			assert.Equal(t, tc.counts, counts, strings.Join(plan, "\n"))
			assert.NotContains(t, strings.Join(plan, "\n"), "SCAN sessions")
		})
	}
}

type unavailableExclusionChildren struct {
	calls int
}

func (q *unavailableExclusionChildren) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	q.calls++
	return nil, errors.New("child probe unavailable")
}

func TestSessionExclusionCountsKeepsFlatCountsOnChildFailure(t *testing.T) {
	t.Parallel()
	f := db.SessionFilter{Project: "exclusions", ExcludeOneShot: true, ExcludeAutomated: true, ExclusionCounts: new(true)}
	counts := &SessionExclusionCounts{OneShot: 1, Automated: 1}
	q := &unavailableExclusionChildren{}
	counts.LoadChildren(t.Context(), q, f, db.SQLiteQueryDialect(), 1)
	assert.Equal(t, 1, q.calls)
	assert.Equal(t, &SessionExclusionCounts{OneShot: 1, Automated: 1}, counts)
}
