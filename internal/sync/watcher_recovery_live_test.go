package sync

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWatcherLivePathWhileFullSyncIsQueued(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := newFakeWatchBackend()
		calls := make(chan WatchBatch, 4)
		release := make(chan struct{})
		done := sync.OnceFunc(func() { close(release) })
		w, err := newLiveWatcherWithBackend(0, 0, func(_ context.Context, batch WatchBatch) error {
			calls <- batch
			if len(batch.Paths) > 0 && batch.Paths[0] == "/slow" {
				<-release
			}
			return nil
		}, backend, 32, 4096)
		require.NoError(t, err)
		w.Start()
		defer w.Stop()
		defer done()
		backend.sendEvent(t, "/slow")
		require.Equal(t, []string{"/slow"}, receiveWatchBatch(t, calls).Paths)
		w.eventSink.Add(backendEvent{Op: backendOpFullSync})
		w.eventSink.Add(backendEvent{Path: "/new", Op: backendOpWrite})
		w.eventSink.signal()
		select {
		case batch := <-calls:
			require.Equal(t, []string{"/new"}, batch.Paths)
		case <-time.After(time.Second):
			require.FailNow(t, "new watched path did not run while full sync marker waited")
		}
		done()
		require.True(t, receiveWatchBatch(t, calls).FullSync)
	})
}
