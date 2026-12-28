package runtimestate_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
)

func TestWatchRuntimeRecordStopsDaemonOnceRecordIsRemoved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(dir, "daemon.1234.json")
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
		stopped := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtimestate.WatchRuntimeRecord(t.Context(), path, time.Minute, func() { close(stopped) })
		}()

		time.Sleep(3 * time.Minute)
		synctest.Wait()
		select {
		case <-stopped:
			require.Fail(t, "a daemon whose record exists must keep running")
		default:
		}

		require.NoError(t, os.Remove(path))
		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case <-stopped:
		default:
			require.Fail(t, "a daemon whose record was removed must stop")
		}
		<-done
	})
}

func TestWatchRuntimeRecordReturnsOnShutdownWithoutStopping(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(dir, "daemon.1234.json")
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
		ctx, cancel := context.WithCancel(t.Context())
		stops := 0
		done := make(chan struct{})
		go func() {
			defer close(done)
			runtimestate.WatchRuntimeRecord(ctx, path, time.Minute, func() { stops++ })
		}()

		// Shutdown removes the record after canceling the daemon context.
		cancel()
		<-done
		require.NoError(t, os.Remove(path))
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		assert.Zero(t, stops)
	})
}
