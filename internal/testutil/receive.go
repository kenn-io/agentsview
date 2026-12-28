package testutil

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"
)

// RequireReceiveWithin returns the next value from ch. It prints every
// goroutine and fails the test when none arrives within timeout.
func RequireReceiveWithin[T any](t *testing.T, ch <-chan T, timeout time.Duration) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(timeout):
		stacktest.Dump(t)
		require.FailNow(t, "timed out waiting for channel value")
		var zero T
		return zero
	}
}
