package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBoundedLRUTrimToByteBudget(t *testing.T) {
	t.Parallel()
	var memo BoundedLRU[string, string]
	memo.Add("a", "value-a", 1)
	memo.Add("b", "value-b", 2)
	memo.Trim(2)
	assert.Equal(t, []string{"b"}, memo.Keys())
	assert.EqualValues(t, 2, memo.Bytes)
	memo.Trim(0)
	assert.Empty(t, memo.Keys())
	assert.Zero(t, memo.Len())
	assert.Zero(t, memo.Bytes)
}
