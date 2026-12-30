package usagedb_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/kept"
)

func TestTopSessionMemoCountsGroupMetadata(t *testing.T) {
	base := usagedb.TopSessionBytes(usagedb.TopSessionEntry{})
	for _, tc := range []struct {
		name  string
		entry usagedb.TopSessionEntry
		bytes int64
	}{
		{"machine", usagedb.TopSessionEntry{Machine: "host-a.example"}, 14},
		{"key", usagedb.TopSessionEntry{GroupKey: "job-a"}, 5},
		{"label", usagedb.TopSessionEntry{GroupLabel: "Daily digest"}, 12},
		{"title", usagedb.TopSessionEntry{SessionName: "Daily digest · Oct 07 12:00"}, 28},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.bytes, usagedb.TopSessionBytes(tc.entry)-base)
		})
	}
}

func TestDailyUsageMemoCountsPairwiseSides(t *testing.T) {
	t.Parallel()
	sessions := make([]string, 8192)
	for i := range sessions {
		sessions[i] = fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
	}
	models := make(map[string]usagedb.UsagePairwiseValue, 256)
	for i := range 256 {
		models[fmt.Sprintf("model-%d", i)] = usagedb.UsagePairwiseValue{Sessions: sessions}
	}
	result := usagedb.DailyUsageResult{Pairwise: &usagedb.UsagePairwiseSides{Models: models}}
	var reads kept.Reads[usagedb.DailyUsageResult]
	loads := 0
	for range 2 {
		_, err := reads.Do(t.Context(), "selection", "revision", func(context.Context) (usagedb.DailyUsageResult, error) { loads++; return result, nil })
		require.NoError(t, err)
	}
	assert.Equal(t, 2, loads)
}
