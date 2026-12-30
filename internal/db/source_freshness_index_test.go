package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSourceFreshnessSnapshotQueryUsesCoveringIndex(t *testing.T) {
	t.Parallel()
	database := coretest.Open(t)
	plan := coretest.QueryPlanOf(t, database, db.SourceFreshnessSessionsQueryForTest+"(?) AND file_path IN (SELECT value FROM json_each(?))", "opencode", `["/example"]`)
	assert.Contains(t, plan, "COVERING INDEX idx_sessions_source_freshness")
}
