package sourcefile

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser/claude"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func TestClaudeSplitScanDoesNotWaitWhenBudgetCannotExtend(t *testing.T) {
	t.Parallel()
	budget := sessionwrite.NewParseRetentionBudget(1 << 20)
	processor := &Processor{Writer: &sessionwrite.Writer{ParseRetentionBudget: budget}}
	appendLease, err := budget.Acquire(t.Context(), 1)
	require.NoError(t, err)
	t.Cleanup(appendLease.Release)
	otherWeight := budget.Capacity - appendLease.Weight
	require.True(t, budget.Weighted.TryAcquire(otherWeight))
	otherLease := &sessionwrite.ParseRetentionLease{Budget: budget, Weight: otherWeight}
	t.Cleanup(otherLease.Release)

	lease, err := processor.reserveClaudeSplitScan(
		appendLease, claude.ClaudeSplitScanWindow,
	)
	require.ErrorIs(t, err, errSplitScanNoCapacity)
	assert.Nil(t, lease)
	require.True(t, budget.Weighted.TryAcquire(appendLease.Weight),
		"a failed split scan should release the append lease")
	budget.Weighted.Release(appendLease.Weight)
}
