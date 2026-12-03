package sync

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteTurnHoldDrop(t *testing.T) {
	acquired, released := 0, 0
	ctx := WithWriteTurn(t.Context(), func(context.Context) (func(), error) {
		acquired++
		return func() { released++ }, nil
	})
	turn := writeTurnFrom(ctx)
	require.NoError(t, turn.hold(ctx))
	require.NoError(t, turn.hold(ctx))
	turn.drop()
	turn.drop()
	require.Equal(t, 1, acquired)
	require.Equal(t, 1, released)
	release, err := HoldWriteTurn(t.Context())
	require.NoError(t, err)
	release()
}

func TestWriteTurnFailureAbortsBatch(t *testing.T) {
	want := errors.New("lock failed")
	ctx := WithWriteTurn(t.Context(), func(context.Context) (func(), error) { return nil, want })
	e := &Engine{}
	results := make(chan syncJob, 1)
	results <- syncJob{}
	stats := e.collectAndBatchWithOptions(ctx, results, 1, 1, nil, syncWriteDefault, collectAndBatchOptions{})
	require.True(t, stats.Aborted)
	require.Zero(t, stats.Synced)
}
