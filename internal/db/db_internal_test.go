package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenIsolatedStartsNoWALCheckpointLoop(t *testing.T) {
	t.Parallel()
	d, err := OpenIsolated(t.Context(), filepath.Join(t.TempDir(), "capture.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	d.checkpointMu.Lock()
	stop := d.checkpointStop
	d.checkpointMu.Unlock()
	assert.Nil(t, stop)
}

func TestResolveToolCallsPanicsOnLengthMismatch(t *testing.T) {
	t.Parallel()
	defer func() {
		r := recover()
		require.NotNil(t, r, "expected panic, got none")
		msg, ok := r.(string)
		assert.True(t, ok && strings.Contains(msg, "resolveToolCalls"),
			"unexpected panic value: %v", r)
	}()

	msgs := []Message{
		{SessionID: "s1", Ordinal: 0, Role: "user"},
		{SessionID: "s1", Ordinal: 1, Role: "assistant"},
	}
	ids := []int64{1} // length mismatch
	resolveToolCalls(msgs, ids)
}
