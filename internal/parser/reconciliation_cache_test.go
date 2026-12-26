package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReconciliationCacheAddIntIncrementsEachKeyIndependently(t *testing.T) {
	t.Parallel()
	ctx, cleanup, err := WithReconciliationCache(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })

	first, err := reconciliationCacheAddInt(ctx, "first")
	require.NoError(t, err)
	second, err := reconciliationCacheAddInt(ctx, "first")
	require.NoError(t, err)
	other, err := reconciliationCacheAddInt(ctx, "other")
	require.NoError(t, err)

	assert.Equal(t, 0, first)
	assert.Equal(t, 1, second)
	assert.Equal(t, 0, other)
}

func TestReconciliationCacheWritesMonotonicAcrossReset(t *testing.T) {
	t.Parallel()
	assert.Zero(t, ReconciliationCacheWrites(t.Context()))

	ctx, cleanup, err := WithReconciliationCache(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })

	assert.Zero(t, ReconciliationCacheWrites(ctx))
	require.NoError(t, reconciliationCachePut(ctx, "put-key", "v1"))
	assert.Equal(t, int64(1), ReconciliationCacheWrites(ctx))
	require.NoError(t, reconciliationCacheAppend(ctx, "append-key", "v2"))
	assert.Equal(t, int64(2), ReconciliationCacheWrites(ctx))
	_, err = reconciliationCacheAddInt(ctx, "int-key")
	require.NoError(t, err)
	assert.Equal(t, int64(3), ReconciliationCacheWrites(ctx))

	ResetReconciliationCache(ctx)
	assert.Equal(t, int64(3), ReconciliationCacheWrites(ctx))
}
