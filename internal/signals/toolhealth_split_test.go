package signals

import (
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
