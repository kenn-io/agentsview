package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChDeltaDedupEvents(t *testing.T) {
	t.Parallel()

	makeRow := func(source, agent, claudeMsg, claudeReq, sourceUUID, dedupKey string) []any {
		row := make([]any, 12)
		row[4] = source
		row[7] = agent
		row[8] = claudeMsg
		row[9] = claudeReq
		row[10] = sourceUUID
		row[11] = dedupKey
		return row
	}

	rows := [][]any{
		// Claude takes precedence over source_uuid and usage_dedup_key.
		makeRow("message", "claude", "m1", "r1", "u1", "d1"),
		// Duplicate Claude pair collapses to one event.
		makeRow("message", "claude", "m1", "r1", "", ""),
		// Message with agent + source_uuid.
		makeRow("message", "codex", "", "", "uuid-1", "d2"),
		// Non-message ignores source_uuid and falls back to usage_dedup_key.
		makeRow("event", "codex", "", "", "uuid-ignored", "dk-1"),
		// Message without agent ignores source_uuid and falls back to usage_dedup_key.
		makeRow("message", "", "", "", "uuid-no-agent", "dk-2"),
		// Row-local identity (no claude/source_uuid/usage_dedup_key) is omitted.
		makeRow("message", "claude", "", "", "", ""),
	}

	got := chDeltaDedupEvents(rows)
	assert.Equal(t, []string{
		"claude:m1:r1",
		"source:codex:uuid-1",
		"usage:dk-1",
		"usage:dk-2",
	}, got)
	assert.Nil(t, chDeltaDedupEvents(nil))
}

func TestChDirtyBucketBoundsSQL(t *testing.T) {
	t.Parallel()

	t.Run("exact_buckets_deduplicated_and_sorted", func(t *testing.T) {
		t.Parallel()
		units := []chRollupDirtyUnit{
			{sessionID: "s2", bucketKey: 1800},
			{sessionID: "s1", bucketKey: 0},
			{sessionID: "s3", bucketKey: 1800},
			{sessionID: "s4", bucketKey: -900},
		}
		sqlText, args := chDirtyBucketBoundsSQL(units)
		assert.Equal(t,
			"((ts_key >= fromUnixTimestamp64Micro(?) AND ts_key < fromUnixTimestamp64Micro(?)) OR "+
				"(ts_key >= fromUnixTimestamp64Micro(?) AND ts_key < fromUnixTimestamp64Micro(?)) OR "+
				"(ts_key >= fromUnixTimestamp64Micro(?) AND ts_key < fromUnixTimestamp64Micro(?)))",
			sqlText,
		)
		assert.Equal(t, []any{
			int64(-900 * 1_000_000), int64(0),
			int64(0), int64(900 * 1_000_000),
			int64(1800 * 1_000_000), int64(2700 * 1_000_000),
		}, args)
	})

	t.Run("many_buckets_collapse_to_span", func(t *testing.T) {
		t.Parallel()
		units := make([]chRollupDirtyUnit, 40)
		for i := range units {
			units[i] = chRollupDirtyUnit{sessionID: "s", bucketKey: int64((40 - i) * 900)}
		}
		sqlText, args := chDirtyBucketBoundsSQL(units)
		require.Equal(t,
			"ts_key >= fromUnixTimestamp64Micro(?) AND ts_key < fromUnixTimestamp64Micro(?)",
			sqlText,
		)
		assert.Equal(t, []any{
			int64(900 * 1_000_000),
			int64(41 * 900 * 1_000_000),
		}, args)
	})
}
