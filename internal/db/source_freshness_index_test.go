package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSourceFreshnessSnapshotQueryUsesCoveringIndex(t *testing.T) {
	t.Parallel()
	database := testDB(t)
	plan := queryPlanOf(t, database, sourceFreshnessSessionsQuery+"(?) AND file_path IN (SELECT value FROM json_each(?))", "opencode", `["/example"]`)
	assert.Contains(t, plan, "COVERING INDEX idx_sessions_source_freshness")
}
