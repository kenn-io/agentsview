package sync

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/stacktest"

	"go.kenn.io/agentsview/internal/filewatch"
	"go.kenn.io/agentsview/internal/testutil"
)

const fakeWatchTimeout = 5 * time.Second

// fakeWatchBackend lets a test drive a file watcher without a filesystem.
type fakeWatchBackend struct {
	events chan filewatch.BackendEvent
	errors chan error
}

func newFakeWatchBackend() *fakeWatchBackend {
	return &fakeWatchBackend{
		events: make(chan filewatch.BackendEvent),
		errors: make(chan error),
	}
}

func (b *fakeWatchBackend) Events() <-chan filewatch.BackendEvent { return b.events }
func (b *fakeWatchBackend) Errors() <-chan error                  { return b.errors }
func (b *fakeWatchBackend) AddRecursive(string, int) filewatch.RecursiveWatchResult {
	return filewatch.RecursiveWatchResult{Watched: 1}
}
func (b *fakeWatchBackend) AddShallow(string) error { return nil }
func (b *fakeWatchBackend) Remove(string) error     { return nil }
func (b *fakeWatchBackend) Start() error            { return nil }
func (b *fakeWatchBackend) Stop()                   {}
func (b *fakeWatchBackend) Name() string            { return "fake" }

func (b *fakeWatchBackend) sendEvent(t *testing.T, path string) {
	t.Helper()
	b.sendBackendEvent(t, filewatch.BackendEvent{Path: path, Op: filewatch.BackendOpWrite})
}

func (b *fakeWatchBackend) sendBackendEvent(t *testing.T, event filewatch.BackendEvent) {
	t.Helper()
	select {
	case b.events <- event:
	case <-time.After(fakeWatchTimeout):
		stacktest.Dump(t)
		require.FailNowf(t, "test failed", "scheduler did not drain backend event for %q", event.Path)
	}
}

func newWatcherWithBackend(
	batchDelay, minInterval time.Duration, onChange filewatch.WatchCallback,
	backend filewatch.Backend, maxEntries, maxPathBytes int,
) (*filewatch.Watcher, error) {
	return filewatch.NewWatcherWithBackendOptions(
		batchDelay, minInterval, onChange, backend, maxEntries, maxPathBytes,
		filewatch.WatcherOptions{},
	)
}

func newLiveWatcherWithBackend(
	batchDelay, minInterval time.Duration, onChange filewatch.WatchCallback,
	backend filewatch.Backend, maxEntries, maxPathBytes int,
) (*filewatch.Watcher, error) {
	return filewatch.NewWatcherWithBackendOptions(
		batchDelay, minInterval, onChange, backend, maxEntries, maxPathBytes,
		filewatch.WatcherOptions{LivePathHandoffs: true},
	)
}

func receiveWatchBatch(t *testing.T, calls <-chan filewatch.WatchBatch) filewatch.WatchBatch {
	t.Helper()
	return testutil.RequireReceiveWithin(t, calls, fakeWatchTimeout)
}
