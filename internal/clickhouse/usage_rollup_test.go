package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChDeltaDedupEvents(t *testing.T) {
	t.Parallel()
	row := func(source, agent, claudeMsg, claudeReq, sourceUUID, dedupKey string) []any {
		r := make([]any, 12)
		r[4], r[7], r[8], r[9], r[10], r[11] = source, agent, claudeMsg, claudeReq, sourceUUID, dedupKey
		return r
	}
	got := chDeltaDedupEvents([][]any{
		row("message", "claude", "m1", "r1", "u1", "d1"),      // Claude beats source_uuid and usage_dedup_key
		row("message", "claude", "m1", "r1", "", ""),          // duplicate Claude collapses
		row("message", "codex", "", "", "uuid-1", "d2"),       // message + agent + source_uuid
		row("event", "codex", "", "", "uuid-ignored", "dk-1"), // non-message falls back to usage_dedup_key
		row("message", "", "", "", "uuid-no-agent", "dk-2"),   // missing agent falls back to usage_dedup_key
		row("message", "claude", "", "", "", ""),              // row-local omitted
	})
	assert.Equal(t, []string{"claude:m1:r1", "source:codex:uuid-1", "usage:dk-1", "usage:dk-2"}, got)
	assert.Nil(t, chDeltaDedupEvents(nil))
}

func TestChDirtyBucketBoundsSQL(t *testing.T) {
	t.Parallel()
	const pred = "ts_key >= fromUnixTimestamp64Micro(?) AND ts_key < fromUnixTimestamp64Micro(?)"
	t.Run("exact_buckets_deduplicated_and_sorted", func(t *testing.T) {
		t.Parallel()
		sqlText, args := chDirtyBucketBoundsSQL([]chRollupDirtyUnit{{"s2", 1800}, {"s1", 0}, {"s3", 1800}, {"s4", -900}})
		assert.Equal(t, "(("+pred+") OR ("+pred+") OR ("+pred+"))", sqlText)
		assert.Equal(t, []any{int64(-900_000_000), int64(0), int64(0), int64(900_000_000), int64(1800_000_000), int64(2700_000_000)}, args)
	})
	t.Run("many_buckets_collapse_to_span", func(t *testing.T) {
		t.Parallel()
		units := make([]chRollupDirtyUnit, 40)
		for i := range units {
			units[i] = chRollupDirtyUnit{"s", int64((40 - i) * 900)}
		}
		sqlText, args := chDirtyBucketBoundsSQL(units)
		require.Equal(t, pred, sqlText)
		assert.Equal(t, []any{int64(900_000_000), int64(41 * 900_000_000)}, args)
	})
}
