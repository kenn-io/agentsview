package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestClaudeAdvisorResumeUsageOnly(t *testing.T) {
	t.Parallel()
	local := dbtest.OpenTestDB(t)
	id := dbtest.SeedAdvisorUsage(t, local)
	counts, err := local.GetResumeModelCounts(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, []db.ModelCount{{Model: "sonnet", Count: 1}}, counts)
}
