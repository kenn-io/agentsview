package main

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDaemonStartupWaitsForReadinessProbe(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := runtimeTestDir(t)
		// Readiness probes briefly acquire this same lock in the parent
		// process. Keep one held until the child has tried to mark startup.
		release, acquired, err := runtimeStore(dir).TryAcquireStartLock(t.Context())
		require.NoError(t, err)
		require.True(t, acquired)
		release = sync.OnceFunc(release)
		defer release()
		t.Cleanup(func() { UnmarkDaemonStarting(dir) })

		marked := make(chan error, 1)
		go func() {
			marked <- MarkDaemonStarting(t.Context(), dir)
		}()
		synctest.Wait()
		select {
		case err := <-marked:
			require.NoError(t, err)
			require.FailNow(t, "startup proceeded without owning its start lock")
		default:
		}

		release()
		synctest.Wait()
		select {
		case err := <-marked:
			require.NoError(t, err)
		default:
			require.FailNow(t, "startup did not resume after the readiness probe")
		}
		assert.True(t, IsDaemonStarting(t.Context(), dir))
		assert.False(t, isExternalDaemonStarting(t.Context(), dir))
	})
}

func TestDaemonStartupLockWaitCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := runtimeTestDir(t)
		release, acquired, err := runtimeStore(dir).TryAcquireStartLock(t.Context())
		require.NoError(t, err)
		require.True(t, acquired)
		defer release()
		t.Cleanup(func() { UnmarkDaemonStarting(dir) })

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		marked := make(chan error, 1)
		go func() { marked <- MarkDaemonStarting(ctx, dir) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		require.ErrorIs(t, <-marked, context.Canceled)
		assert.True(t, isExternalDaemonStarting(t.Context(), dir),
			"cancelled startup must not claim the readiness probe's lock")
	})
}
