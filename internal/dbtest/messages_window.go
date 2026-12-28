package dbtest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

// AssertWindowExcludeSystem expects system rows at 2, 4, and 6 and reminder-only rows at 3 and 7.
func AssertWindowExcludeSystem(t *testing.T, getWindow func(context.Context, string, db.MessageWindow) ([]db.Message, error)) {
	t.Helper()
	for _, tc := range []struct {
		anchor int
		want   []int
	}{
		{5, []int{0, 1, 5, 8, 9}},
		{1, []int{0, 1, 5, 8}},
		{4, []int{0, 1, 4, 5, 8}},
	} {
		msgs, err := getWindow(t.Context(), "visible", db.MessageWindow{Around: &tc.anchor, Before: 2, After: 2, ExcludeSystem: true})
		require.NoError(t, err)
		ordinals := make([]int, len(msgs))
		for i, msg := range msgs {
			ordinals[i] = msg.Ordinal
		}
		assert.Equal(t, tc.want, ordinals, "anchor %d", tc.anchor)
	}
}
