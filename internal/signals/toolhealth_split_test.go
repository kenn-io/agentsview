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
	for ordinal := range TrailingFactCount/3 + 2 {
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
		state, row = folded, ToolHealthRow{FailureCount: got.FailureCount}

		seeded := SeedIncrementalState(calls, nil, "", "", nil, nil, 0, 0, 0)
		assert.Equal(t, state.PrefixFailureMax, seeded.PrefixFailureMax, "seed %d", ordinal)
		assert.Equal(t, state.TailFailureRun, seeded.TailFailureRun, "seed %d", ordinal)
	}
}

// splitAttempt is one provider call stored as several rows, with the result
// on the first.
func splitAttempt(ordinal, rows int, tool, category, status string) []ToolCallRow {
	calls := make([]ToolCallRow, rows)
	for i := range calls {
		calls[i] = ToolCallRow{
			ToolName: tool, Category: category, ToolUseID: strconv.Itoa(ordinal),
			MessageOrdinal: ordinal, CallIndex: i,
		}
	}
	calls[0].EventStatus = status
	return calls
}

func TestRunawayLoopCountsProviderCalls(t *testing.T) {
	for _, tc := range []struct {
		name  string
		calls int
		want  int
		call  func(int) []ToolCallRow
	}{
		{"three failing patches are not a loop", 3, 0, func(i int) []ToolCallRow {
			return splitAttempt(i, 4, "apply_patch", "Edit", "errored")
		}},
		{"split rows do not dilute failures", 40, 1, func(i int) []ToolCallRow {
			status := "completed"
			if i%2 == 0 && i < 12 {
				status = "errored"
			}
			return splitAttempt(i, 4, "exec", "Bash", status)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []ToolCallRow
			state := SeedIncrementalState(nil, nil, "", "", nil, nil, 0, 0, 0)
			var got ToolHealthResult
			for i := range tc.calls {
				next := tc.call(i)
				calls = append(calls, next...)
				var ok bool
				state, got, ok = state.FoldToolHealth(next, nil, ToolHealthRow{})
				require.True(t, ok)
				full := 0
				if hasRunawayToolLoop(calls) {
					full = 1
				}
				assert.Equal(t, full, got.RunawayToolLoopCount, "fold %d", i)
				seeded := SeedIncrementalState(calls, nil, "", "", nil, nil, 0, 0, 0)
				_, reseeded, ok := seeded.FoldToolHealth(nil, nil, ToolHealthRow{})
				require.True(t, ok)
				assert.Equal(t, full, reseeded.RunawayToolLoopCount, "seed %d", i)
			}
			assert.Equal(t, tc.want, got.RunawayToolLoopCount)
		})
	}
}

func TestMidTaskCompactionIgnoresRowsSplitFromOneCall(t *testing.T) {
	// A script and the file it patched, on both sides of a compaction.
	attempt := func(ordinal int) []ToolCallRow {
		rows := splitAttempt(ordinal, 2, "exec", "Bash", "completed")
		rows[1].ToolName, rows[1].Category = "apply_patch", "Edit"
		return rows
	}
	state := SeedIncrementalState(attempt(0), []int{1}, "", "", nil, nil, 0, 0, 0)
	_, got, ok := state.FoldToolHealth(attempt(2), nil, ToolHealthRow{})
	require.True(t, ok)
	assert.Zero(t, got.MidTaskCompactions)
}
