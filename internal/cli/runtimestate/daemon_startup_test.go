package runtimestate_test

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
)

func TestDaemonStartupWaitsForReadinessProbe(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		// Readiness probes briefly acquire this same lock in the parent
		// process. Keep one held until the child has tried to mark startup.
		release, acquired, err := runtimestate.RuntimeStore(dir).TryAcquireStartLock(t.Context())
		require.NoError(t, err)
		require.True(t, acquired)
		release = sync.OnceFunc(release)
		defer release()
		t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })

		marked := make(chan error, 1)
		go func() {
			marked <- runtimestate.MarkDaemonStarting(t.Context(), dir)
		}()
		synctest.Wait()
		select {
		case err := <-marked:
			require.NoError(t, err)
			require.FailNow(t, "startup proceeded without owning its start lock")
		default:
		}

		release()
		require.NoError(t, <-marked)
		assert.True(t, runtimestate.IsDaemonStarting(t.Context(), dir))
		assert.False(t, runtimestate.IsExternalDaemonStarting(t.Context(), dir))
	})
}

func TestDaemonStartupLockWaitCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := runtimetest.RuntimeTestDir(t)
		release, acquired, err := runtimestate.RuntimeStore(dir).TryAcquireStartLock(t.Context())
		require.NoError(t, err)
		require.True(t, acquired)
		defer release()
		t.Cleanup(func() { runtimestate.UnmarkDaemonStarting(dir) })

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		marked := make(chan error, 1)
		go func() { marked <- runtimestate.MarkDaemonStarting(ctx, dir) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		require.ErrorIs(t, <-marked, context.Canceled)
		assert.True(t, runtimestate.IsExternalDaemonStarting(t.Context(), dir),
			"cancelled startup must not claim the readiness probe's lock")
	})
}
