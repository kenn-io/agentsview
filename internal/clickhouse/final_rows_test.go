package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func partsByName(parts []partInfo) map[string]partInfo {
	m := make(map[string]partInfo, len(parts))
	for _, p := range parts {
		m[p.name] = p
	}
	return m
}

// A merge stays incremental only when every source part already carried
// the merged part's mutation. A source that took the mutation after the
// tracker read it changed rows the tracker counted, so the table is read
// again. A later insert never needed the mutation, so merging it keeps the
// check incremental.
func TestFinalRowsPlanMergeAfterMutation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		before, now []partInfo
		incremental bool
	}{
		{
			name: "mutation finished on a part read before it, then merged",
			before: []partInfo{
				{name: "all_1_5_1_10", partition: "all", minBlock: 1, maxBlock: 5, mutation: 10, rows: 5},
				{name: "all_6_8_1", partition: "all", minBlock: 6, maxBlock: 8, rows: 3},
			},
			now: []partInfo{
				{name: "all_1_8_2_10", partition: "all", minBlock: 1, maxBlock: 8, mutation: 10, rows: 7},
			},
			incremental: false,
		},
		{
			name: "mutated part merged with a later insert",
			before: []partInfo{
				{name: "all_1_9_1_10", partition: "all", minBlock: 1, maxBlock: 9, mutation: 10, rows: 9},
				{name: "all_11_11_0", partition: "all", minBlock: 11, maxBlock: 11, rows: 1},
			},
			now: []partInfo{
				{name: "all_1_11_2_10", partition: "all", minBlock: 1, maxBlock: 11, mutation: 10, rows: 10},
			},
			incremental: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &finalRows{spec: sessionsFinalTable, parts: partsByName(tc.before)}
			_, ok := f.plan(partsByName(tc.now))
			require.Equal(t, tc.incremental, ok)
		})
	}
}

func TestFinalRowsPlanActiveTailMerges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		spec        finalTable
		count       uint64
		before, now []partInfo
		cached      []string
		incremental bool
		wantChanged int
		wantMerged  int
		wantKeep    int
	}{
		{
			name:  "sessions tail merge of 36k rows stays incremental on 190k table",
			spec:  sessionsFinalTable,
			count: 190_000,
			before: []partInfo{
				{name: "all_1_500_4", partition: "all", minBlock: 1, maxBlock: 500, rows: 154_000},
				{name: "all_501_800_3", partition: "all", minBlock: 501, maxBlock: 800, rows: 36_000},
			},
			now: []partInfo{
				{name: "all_1_500_4", partition: "all", minBlock: 1, maxBlock: 500, rows: 154_000},
				{name: "all_501_801_4", partition: "all", minBlock: 501, maxBlock: 801, rows: 36_010},
			},
			incremental: true,
			wantChanged: 1,
		},
		{
			name:  "sessions merge covering at least half of large table falls back to full read",
			spec:  sessionsFinalTable,
			count: 190_000,
			before: []partInfo{
				{name: "all_1_500_4", partition: "all", minBlock: 1, maxBlock: 500, rows: 100_000},
				{name: "all_501_800_3", partition: "all", minBlock: 501, maxBlock: 800, rows: 90_000},
			},
			now: []partInfo{
				{name: "all_1_500_4", partition: "all", minBlock: 1, maxBlock: 500, rows: 100_000},
				{name: "all_501_801_4", partition: "all", minBlock: 501, maxBlock: 801, rows: 95_000},
			},
			incremental: false,
		},
		{
			name:  "sessions small table insert below floor stays incremental",
			spec:  sessionsFinalTable,
			count: 4,
			before: []partInfo{
				{name: "all_1_1_0", partition: "all", minBlock: 1, maxBlock: 1, rows: 4},
			},
			now: []partInfo{
				{name: "all_1_1_0", partition: "all", minBlock: 1, maxBlock: 1, rows: 4},
				{name: "all_2_2_0", partition: "all", minBlock: 2, maxBlock: 2, rows: 2_500},
			},
			incremental: true,
			wantChanged: 1,
		},
		{
			name:  "sessions tail merge with new mutation falls back to full read",
			spec:  sessionsFinalTable,
			count: 190_000,
			before: []partInfo{
				{name: "all_1_500_4", partition: "all", minBlock: 1, maxBlock: 500, rows: 154_000},
				{name: "all_501_800_3", partition: "all", minBlock: 501, maxBlock: 800, rows: 36_000},
			},
			now: []partInfo{
				{name: "all_1_500_4", partition: "all", minBlock: 1, maxBlock: 500, rows: 154_000},
				{name: "all_501_801_4_802", partition: "all", minBlock: 501, maxBlock: 801, mutation: 802, rows: 36_005},
			},
			incremental: false,
		},
		{
			name:  "sessions patch part falls back to full read",
			spec:  sessionsFinalTable,
			count: 190_000,
			before: []partInfo{
				{name: "all_1_500_4", partition: "all", minBlock: 1, maxBlock: 500, rows: 190_000},
			},
			now: []partInfo{
				{name: "all_1_500_4", partition: "all", minBlock: 1, maxBlock: 500, rows: 190_000},
				{name: "patch-all_501_501_0", partition: "all", minBlock: 501, maxBlock: 501, rows: 1},
			},
			incremental: false,
		},
		{
			name: "prices cached 25k tail part merging unseen insert stays incremental",
			spec: pricesFinalTable,
			before: []partInfo{
				{name: "d_1_100_5", partition: "d", minBlock: 1, maxBlock: 100, rows: 3_000_000},
				{name: "d_101_150_3", partition: "d", minBlock: 101, maxBlock: 150, rows: 25_000},
			},
			now: []partInfo{
				{name: "d_1_100_5", partition: "d", minBlock: 1, maxBlock: 100, rows: 3_000_000},
				{name: "d_101_151_4", partition: "d", minBlock: 101, maxBlock: 151, rows: 25_015},
			},
			cached:      []string{"d_101_150_3"},
			incremental: true,
			wantChanged: 1,
			wantKeep:    1,
		},
		{
			name: "prices uncached tail part merging unseen insert falls back to full read",
			spec: pricesFinalTable,
			before: []partInfo{
				{name: "d_1_100_5", partition: "d", minBlock: 1, maxBlock: 100, rows: 3_000_000},
				{name: "d_101_150_3", partition: "d", minBlock: 101, maxBlock: 150, rows: 25_000},
			},
			now: []partInfo{
				{name: "d_1_100_5", partition: "d", minBlock: 1, maxBlock: 100, rows: 3_000_000},
				{name: "d_101_151_4", partition: "d", minBlock: 101, maxBlock: 151, rows: 25_015},
			},
			incremental: false,
		},
		{
			name: "prices merged part above smallFinalPartRows falls back to full read",
			spec: pricesFinalTable,
			before: []partInfo{
				{name: "d_101_150_3", partition: "d", minBlock: 101, maxBlock: 150, rows: smallFinalPartRows},
			},
			now: []partInfo{
				{name: "d_101_151_4", partition: "d", minBlock: 101, maxBlock: 151, rows: smallFinalPartRows + 1},
			},
			cached:      []string{"d_101_150_3"},
			incremental: false,
		},
		{
			name: "prices pure merge of cached parts combines in memory without querying",
			spec: pricesFinalTable,
			before: []partInfo{
				{name: "d_1_10_1", partition: "d", minBlock: 1, maxBlock: 10, rows: 20_000},
				{name: "d_11_20_1", partition: "d", minBlock: 11, maxBlock: 20, rows: 20_000},
			},
			now: []partInfo{
				{name: "d_1_20_2", partition: "d", minBlock: 1, maxBlock: 20, rows: 40_000},
			},
			cached:      []string{"d_1_10_1", "d_11_20_1"},
			incremental: true,
			wantMerged:  1,
		},
		{
			name: "prices pure merge of uncached parts needs no reads",
			spec: pricesFinalTable,
			before: []partInfo{
				{name: "d_1_10_1", partition: "d", minBlock: 1, maxBlock: 10, rows: 200_000},
				{name: "d_11_20_1", partition: "d", minBlock: 11, maxBlock: 20, rows: 200_000},
			},
			now: []partInfo{
				{name: "d_1_20_2", partition: "d", minBlock: 1, maxBlock: 20, rows: 400_000},
			},
			incremental: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cached := map[string][]finalRow{}
			for _, name := range tc.cached {
				cached[name] = nil
			}
			f := &finalRows{
				spec:   tc.spec,
				count:  tc.count,
				parts:  partsByName(tc.before),
				cached: cached,
			}
			plan, ok := f.plan(partsByName(tc.now))
			require.Equal(t, tc.incremental, ok)
			if !ok {
				return
			}
			assert.Len(t, plan.changed, tc.wantChanged)
			assert.Len(t, plan.merged, tc.wantMerged)
			assert.Len(t, plan.keep, tc.wantKeep)
		})
	}
}

func TestFinalRowsCacheBudgetPrefersNewestParts(t *testing.T) {
	t.Parallel()
	parts := []partInfo{
		{name: "p_1_10", minBlock: 1, maxBlock: 10, rows: 100},
		{name: "p_11_20", minBlock: 11, maxBlock: 20, rows: 100},
		{name: "p_21_30", minBlock: 21, maxBlock: 30, rows: 100},
	}
	selected := selectCachedParts(parts, 220)
	require.Len(t, selected, 2)
	assert.Equal(t, "p_21_30", selected[0].name)
	assert.Equal(t, "p_11_20", selected[1].name)

	cached := map[string][]finalRow{
		"p_1_10":  make([]finalRow, 100),
		"p_11_20": make([]finalRow, 100),
		"p_21_30": make([]finalRow, 100),
	}
	evictCachedParts(cached, partsByName(parts), 220)
	assert.NotContains(t, cached, "p_1_10")
	assert.Contains(t, cached, "p_11_20")
	assert.Contains(t, cached, "p_21_30")
}
