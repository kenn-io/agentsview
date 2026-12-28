//go:build !windows

package runtimestate_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
)

func TestReplicaWatchLifecyclePublishesAndDeliversWake(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	wake, cleanup, err := runtimestate.InstallReplicaWatchLifecycle(
		dir, "pg", "team",
	)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	require.NoError(t, runtimestate.NotifyReplicaWatchLifecycle(
		t.Context(), dir, "pg", "team",
	))
	select {
	case <-wake:
	case <-time.After(time.Second):
		require.FailNow(t, "replica watch owner did not receive lifecycle wake")
	}
}
