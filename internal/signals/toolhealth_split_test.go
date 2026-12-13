package signals

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetryCountIgnoresRowsSplitFromOneCall(t *testing.T) {
	// One attempt is a script row followed by a row per patched file.
	attempt := func(ordinal int, id string) []ToolCallRow {
		rows := []ToolCallRow{{ToolName: "exec", Category: "Bash", InputJSON: "script"}}
		for range 3 {
			rows = append(rows, ToolCallRow{ToolName: "apply_patch", Category: "Edit", InputJSON: "patch"})
		}
		for i := range rows {
			rows[i].MessageOrdinal, rows[i].CallIndex, rows[i].ToolUseID = ordinal, i, id
		}
		return rows
	}
	patch := func(ordinal int, id string) []ToolCallRow {
		return attempt(ordinal, id)[1:]
	}
	for _, tc := range []struct {
		name    string
		attempt func(int, string) []ToolCallRow
	}{{"code mode", attempt}, {"top-level patch", patch}} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []ToolCallRow
			state := SeedIncrementalState(nil, nil, "", "", nil, nil, 0, 0, 0)
			row := ToolHealthRow{}
			for i, want := range []int{0, 0, 2, 3} {
				next := tc.attempt(i, string(rune('a'+i)))
				calls = append(calls, next...)
				assert.Equal(t, want, ComputeToolHealth(calls).RetryCount, "full %d", i)
				folded, got, ok := state.FoldToolHealth(next, nil, row)
				require.True(t, ok)
				assert.Equal(t, want, got.RetryCount, "fold %d", i)
				state, row = folded, ToolHealthRow{RetryCount: got.RetryCount}
				seeded := SeedIncrementalState(calls, nil, "", "", nil, nil, 0, 0, 0)
				assert.Equal(t, state.RetryRunLen, seeded.RetryRunLen, "seed %d", i)
			}
		})
	}
}

func TestFailureStreakIgnoresRowsSplitFromOneCall(t *testing.T) {
	var calls []ToolCallRow
	state := SeedIncrementalState(nil, nil, "", "", nil, nil, 0, 0, 0)
	row := ToolHealthRow{}
	// Enough failing attempts to push early rows out of the trailing window.
	for ordinal := range TrailingFactCount {
		id := strconv.Itoa(ordinal)
		next := []ToolCallRow{
			{ToolName: "exec", Category: "Bash", EventStatus: "errored"},
			{ToolName: "apply_patch", Category: "Edit"},
			{ToolName: "apply_patch", Category: "Edit"},
		}
		for i := range next {
			next[i].MessageOrdinal, next[i].CallIndex, next[i].ToolUseID = ordinal, i, id
		}
		calls = append(calls, next...)
		want := ordinal + 1
		assert.Equal(t, want, ComputeToolHealth(calls).ConsecutiveFailureMax, "full %d", ordinal)

		folded, got, ok := state.FoldToolHealth(next, nil, row)
		require.True(t, ok)
		assert.Equal(t, want, got.ConsecutiveFailureMax, "fold %d", ordinal)
		assert.Equal(t, want, got.FinalFailureStreak, "fold final %d", ordinal)
		assert.Equal(t, want, got.FailureCount, "fold count %d", ordinal)
		state, row = folded, ToolHealthRow{FailureCount: got.FailureCount}

		seeded := SeedIncrementalState(calls, nil, "", "", nil, nil, 0, 0, 0)
		assert.Equal(t, state.PrefixFailureMax, seeded.PrefixFailureMax, "seed %d", ordinal)
		assert.Equal(t, state.TailFailureRun, seeded.TailFailureRun, "seed %d", ordinal)
	}
}
