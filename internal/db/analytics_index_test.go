package db_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestStartupStatsKeepFTSSegmentDeletesIndexed(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	checkPlans := func() {
		t.Helper()
		for _, table := range []string{
			"messages_fts_data", "recall_entries_fts_data", "recall_evidence_fts_data",
		} {
			func() {
				rows, err := d.Writer().Query(t.Context(),
					`EXPLAIN QUERY PLAN DELETE FROM `+table+` WHERE id>=? AND id<=?`, 10, 20)
				require.NoError(t, err)
				defer func() { require.NoError(t, rows.Close()) }()
				details := coretest.ExplainQueryPlanDetails(t, rows)
				require.NoError(t, rows.Err())
				assert.Contains(t, strings.Join(details, "\n"), "SEARCH "+table+" USING INTEGER PRIMARY KEY")
			}()
		}
	}
	checkPlans()

	for _, id := range []string{"a", "b", "c"} {
		coretest.InsertSession(t, d, id, "project")
		coretest.InsertMessages(t, d, coretest.UserMsg(id, 0, "Investigate authentication latency"))
	}
	require.NoError(t, d.Close())
	d, err = db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	checkPlans()
}
