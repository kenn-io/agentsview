package usagedb_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/usagedb"
)

func TestUsageSlot(t *testing.T) {
	t.Parallel()
	base := usagedb.UsageSlot(usagedb.UsageFilter{}, true)
	require.NotEmpty(t, base)
	require.Equal(t, base, usagedb.UsageSlot(usagedb.UsageFilter{Partial: true, ModelAliases: map[string]string{"m": "g"}, SkipSessionCounts: true, PairwiseSides: true, TopSessionsSort: "tokens", TopSessionsByGroup: true, TopSessionsTokenTypes: usagedb.UsageTokenTypeOutput}, true))
	require.NotEqual(t, base, usagedb.UsageSlot(usagedb.UsageFilter{ProjectLabels: []string{}}, true))
	require.NotEqual(t, base, usagedb.UsageSlot(usagedb.UsageFilter{Breakdowns: true}, true))
	require.Equal(t, base, usagedb.UsageSlot(usagedb.UsageFilter{Breakdowns: true}, false))
	require.NotEqual(t, base, usagedb.UsageSlot(usagedb.UsageFilter{From: "2026-01-01"}, true))
	for _, termination := range []string{"active", "stale", "unclean", "\xff"} {
		require.Empty(t, usagedb.UsageSlot(usagedb.UsageFilter{Termination: termination}, true))
	}
}
