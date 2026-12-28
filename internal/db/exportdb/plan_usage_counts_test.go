package exportdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestExportPlanOnlyEmptyCost(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.SeedPlanUsageCountSessions(t, d.DB)
	started := "2026-09-10T10:00:00Z"
	_, err := d.WriteSessionBatch([]db.SessionBatchWrite{{
		Session: db.Session{
			ID: "codex-cloud:unchecked", Project: "alpha", Machine: "m1", Agent: "codex-cloud",
			StartedAt: &started, CreatedAt: started, MessageCount: 1, UserMessageCount: 1, DataVersion: 1,
		},
		Messages: []db.Message{{
			SessionID: "codex-cloud:unchecked", Role: "user", Content: "user", Timestamp: started,
		}},
		ReplaceMessages: true, DataVersion: 1,
	}})
	require.NoError(t, err)

	result, err := d.ExportSessionSummaries(t.Context(), SessionExportOptions{Limit: 10})
	require.NoError(t, err)
	rows := map[string]SessionSummaryRow{}
	for _, row := range result.Rows {
		rows[row.ID] = row
	}

	planOnly := rows["codex-cloud:plan-a"]
	assert.Nil(t, planOnly.ModelUsage, "a plan-only session exports no token or cost figures")
	require.NotNil(t, planOnly.PlanUsage)
	assert.Equal(t, new(2.25), planOnly.PlanUsage.WeeklyPercent)
	assert.Equal(t, &db.CaptureCoverageView{LastCaptureAt: "2026-10-01T12:30:00Z", UncapturedTurns: 3},
		planOnly.CaptureCoverage)

	partly := rows["codex-cloud:partly"]
	require.NotNil(t, partly.ModelUsage, "captured tokens still export")
	assert.Equal(t, 100, partly.ModelUsage.InputTokens)
	assert.Nil(t, partly.PlanUsage, "a coverage-only row has no plan usage")
	assert.Equal(t, &db.CaptureCoverageView{LastCaptureAt: "2026-09-12T00:00:00Z", UncapturedTurns: 2},
		partly.CaptureCoverage)

	claude := rows["claude-a"]
	assert.Nil(t, claude.PlanUsage)
	assert.Nil(t, claude.CaptureCoverage)

	unchecked := rows["codex-cloud:unchecked"]
	assert.Nil(t, unchecked.ModelUsage,
		"a codex-cloud session with no plan usage row yet has unknown, not zero, usage")
	assert.Nil(t, unchecked.PlanUsage)

	// Other sessions without usage keep the zero model usage they always had.
	idle := rows["claude-idle"]
	require.NotNil(t, idle.ModelUsage)
	assert.Empty(t, idle.ModelUsage.Models)
}
