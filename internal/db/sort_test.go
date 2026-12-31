package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidSortKeyAndDefaultDirection(t *testing.T) {
	t.Parallel()
	assert.True(t, ValidSortKey(""), "empty key is valid (default)")
	assert.True(t, ValidSortKey("failures"))
	assert.False(t, ValidSortKey("bogus"))

	assert.True(t, SortDefaultDescending("recent"), "recent defaults descending")
	assert.True(t, SortDefaultDescending(""), "empty key defaults to recent (descending)")
	assert.False(t, SortDefaultDescending("messages"), "non-recent keys default ascending")
}
