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

	first, err := ReconciliationCacheAddInt(ctx, "first")
	require.NoError(t, err)
	second, err := ReconciliationCacheAddInt(ctx, "first")
	require.NoError(t, err)
	other, err := ReconciliationCacheAddInt(ctx, "other")
	require.NoError(t, err)

	assert.Equal(t, 0, first)
	assert.Equal(t, 1, second)
	assert.Equal(t, 0, other)
}
