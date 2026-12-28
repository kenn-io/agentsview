package coretest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// AssertStringSetsEqual checks that two slices contain the same
// elements regardless of order.
func AssertStringSetsEqual(t *testing.T, got, want []string) {
	t.Helper()
	assert.ElementsMatch(t, want, got)
}
