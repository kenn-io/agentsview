package main

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/server"
)

// A burst of sync emits spread across the broadcaster's coalescing window
// costs the prewarm two passes (leading and trailing edge), rather than one per
// emit.
func TestAnalyticsPrewarmHonorsBroadcasterCoalescing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 100 * time.Millisecond
		b := server.NewBroadcaster(interval)
		wakes, unsubscribe := b.Subscribe()
		defer unsubscribe()

		var passes atomic.Int32
		pass := func(context.Context) error {
			passes.Add(1)
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runAnalyticsPrewarm(ctx, pass, func() string { return "" }, wakes, make(chan struct{}))
		}()
		defer func() { cancel(); <-done }()

		synctest.Wait()
		require.EqualValues(t, 1, passes.Load(), "startup pass")

		// Five emits 10ms apart land inside one coalescing window.
		for range 5 {
			b.Emit("sync")
			synctest.Sleep(10 * time.Millisecond)
		}
		synctest.Sleep(interval)
		synctest.Wait()
		require.EqualValues(t, 3, passes.Load(), "startup, leading edge, and one trailing edge")
	})
}
