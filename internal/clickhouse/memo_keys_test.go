package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db/usagedb"
)

// Arguments that render the same when joined by spaces must still name
// different listings, or one filter's sessions would answer another's.
func TestAnalyticsSessionMemoKeyKeepsArgumentBoundaries(t *testing.T) {
	a := analyticsSessionMemoKey("s.project IN (?, ?)", []any{"a b", "c"})
	b := analyticsSessionMemoKey("s.project IN (?, ?)", []any{"a", "b c"})
	require.NotEqual(t, a, b)
	require.NotEqual(t, a, analyticsSessionMemoKey("s.project IN (?, ?)", []any{"a b", 1}))
}

func TestUsageRowMemoKeyKeepsReadInputsDistinct(t *testing.T) {
	f := usagedb.UsageFilter{Timezone: "UTC", From: "2026-01-12", To: "2026-01-12"}
	a, err := usageRowMemoKeyFor("daily", f, "", "digest", [][2]string{{"a b", "c"}})
	require.NoError(t, err)
	b, err := usageRowMemoKeyFor("daily", f, "", "digest", [][2]string{{"a", "b c"}})
	require.NoError(t, err)
	require.NotEqual(t, a, b)
	c, err := usageRowMemoKeyFor("daily", usagedb.UsageFilter{Timezone: "UTC", From: "2026-01-12", To: "2026-01-13"}, "", "digest", nil)
	require.NoError(t, err)
	d, err := usageRowMemoKeyFor("daily", f, "", "digest", nil)
	require.NoError(t, err)
	require.NotEqual(t, c, d)
	f.PairwiseSides = true
	e, err := usageRowMemoKeyFor("daily", f, "", "digest", nil)
	require.NoError(t, err)
	require.NotEqual(t, d, e)
}

// A termination filter that compares session times with the current time
// selects other sessions as time passes without any write, so its rows
// must not be answered from the memo. Other filters are kept.
func TestUsageRowMemoSkipsTimeDependentTermination(t *testing.T) {
	for _, c := range []struct {
		termination string
		kept        bool
	}{
		{"", true},
		{"clean", true},
		{"awaiting_user", true},
		{"active", false},
		{"stale", false},
		{"unclean", false},
		{"clean,active", false},
	} {
		f := usagedb.UsageFilter{Timezone: "UTC", From: "2026-01-12", To: "2026-01-12", Termination: c.termination}
		slot, err := usageRowMemoKeyFor("daily", f, "", "digest", nil)
		require.NoError(t, err)
		require.Equal(t, c.kept, slot != "", c.termination)
	}
}
