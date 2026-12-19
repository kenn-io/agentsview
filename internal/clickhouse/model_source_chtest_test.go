//go:build chtest

package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelSourceReparseClickHouseRepushesSession(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Greater(t, len(messages), 1)
	messages[1].ModelSource = "entry"
	require.NoError(t, local.ReplaceSessionMessages(ctx, fixtureAlphaID, messages))
	result, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.False(t, result.Full)
	assert.Zero(t, result.Errors)
	assert.Equal(t, 1, result.SessionsPushed)
	got, err := store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Greater(t, len(got), 1)
	assert.Equal(t, "entry", got[1].ModelSource)
	messages[1].ModelSource = "inherited"
	require.NoError(t, local.ReplaceSessionMessages(ctx, fixtureAlphaID, messages))
	result, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, result.SessionsPushed)
	got, err = store.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.Greater(t, len(got), 1)
	assert.Equal(t, "inherited", got[1].ModelSource)
}
