package testutil

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"
)

const watchBackendTimeout = 5 * time.Second

// WatchBackend is a file watch backend that a test drives by hand. The types
// are parameters because the tests inside internal/filewatch use it, so this
// package cannot import filewatch.
type WatchBackend[Event, Result any] struct {
	// EventCh carries the events. A test can send on it directly, or replace
	// it before the watcher starts.
	EventCh chan Event
	errors  chan error
	added   Result
}

// NewWatchBackend returns a backend that answers every AddRecursive with added.
func NewWatchBackend[Event, Result any](added Result) *WatchBackend[Event, Result] {
	return &WatchBackend[Event, Result]{
		EventCh: make(chan Event), errors: make(chan error), added: added,
	}
}

func (b *WatchBackend[Event, Result]) Events() <-chan Event            { return b.EventCh }
func (b *WatchBackend[Event, Result]) Errors() <-chan error            { return b.errors }
func (b *WatchBackend[Event, Result]) AddRecursive(string, int) Result { return b.added }
func (b *WatchBackend[Event, Result]) AddShallow(string) error         { return nil }
func (b *WatchBackend[Event, Result]) Remove(string) error             { return nil }
func (b *WatchBackend[Event, Result]) Start() error                    { return nil }
func (b *WatchBackend[Event, Result]) Stop()                           {}
func (b *WatchBackend[Event, Result]) Name() string                    { return "fake" }

// SendEvent delivers event, and fails the test when the watcher does not take it.
func (b *WatchBackend[Event, Result]) SendEvent(t *testing.T, event Event) {
	t.Helper()
	requireSend(t, b.EventCh, event)
}

// SendError delivers err, and fails the test when the watcher does not take it.
func (b *WatchBackend[Event, Result]) SendError(t *testing.T, err error) {
	t.Helper()
	requireSend(t, b.errors, err)
}

func requireSend[T any](t *testing.T, ch chan<- T, value T) {
	t.Helper()
	select {
	case ch <- value:
	case <-time.After(watchBackendTimeout):
		stacktest.Dump(t)
		require.FailNowf(t, "test failed", "watcher did not take %+v", value)
	}
}
