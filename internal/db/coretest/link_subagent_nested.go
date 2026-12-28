package coretest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func QueryPlanDetails(t *testing.T, d *db.DB, topLevelOnly bool, sql string, args ...any) string {
	t.Helper()
	rows, err := d.Reader().Query(t.Context(), "EXPLAIN QUERY PLAN "+sql, args...)
	RequireNoError(t, err, "EXPLAIN QUERY PLAN")
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		if !topLevelOnly || parent == 0 {
			details = append(details, detail)
		}
	}
	require.NoError(t, rows.Err())
	return strings.Join(details, "\n")
}

// QueryPlanOf returns the EXPLAIN QUERY PLAN detail lines for sql.
func QueryPlanOf(t *testing.T, d *db.DB, sql string, args ...any) string {
	t.Helper()
	return QueryPlanDetails(t, d, false, sql, args...)
}
