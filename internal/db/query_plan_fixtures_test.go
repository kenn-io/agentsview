package db

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

// explainQueryPlanDetails scans the detail column of an EXPLAIN QUERY PLAN
// result set.
func explainQueryPlanDetails(t *testing.T, rows *sql.Rows) []string {
	t.Helper()
	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	return details
}
