package codex

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestCodexThreadCompletionPortDoesNotThrottlePollingThreads(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	workers := runtime.NumCPU()
	previous := runtime.GOMAXPROCS(workers + 2)
	t.Cleanup(func() { runtime.GOMAXPROCS(previous) })
	port, err := createCodexThreadCompletionPort()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, windows.CloseHandle(port)) })
	var bytes uint32
	var key uintptr
	var completed *windows.Overlapped
	// Keep this caller associated with the port across the setup waits below.
	require.ErrorIs(t, windows.GetQueuedCompletionStatus(port, &bytes, &key, &completed, 0), windows.WAIT_TIMEOUT)
	var release atomic.Bool
	var done sync.WaitGroup
	t.Cleanup(func() { release.Store(true); done.Wait() })
	ready := make(chan error, workers)
	for range workers {
		done.Go(func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			var marker windows.Overlapped
			err := windows.PostQueuedCompletionStatus(port, 0, 0, &marker)
			if err == nil {
				var bytes uint32
				var key uintptr
				var completed *windows.Overlapped
				// The packet is already queued; the wait only guards a broken setup.
				const waitMillis = uint32(10 * time.Second / time.Millisecond)
				err = windows.GetQueuedCompletionStatus(port, &bytes, &key, &completed, waitMillis)
			}
			ready <- err
			// A thread stays associated with the port after its poll returns.
			// Keep it runnable, as a Go thread doing other work can be.
			for !release.Load() {
			}
			runtime.KeepAlive(&marker)
		})
		select {
		case err := <-ready:
			require.NoError(t, err)
		case <-time.After(15 * time.Second):
			require.FailNow(t, "polling thread did not become ready")
		}
	}

	var notification windows.Overlapped
	require.NoError(t, windows.PostQueuedCompletionStatus(port, 0, 0, &notification))
	require.NoError(t, windows.GetQueuedCompletionStatus(port, &bytes, &key, &completed, 0))
	require.Same(t, &notification, completed)
}
