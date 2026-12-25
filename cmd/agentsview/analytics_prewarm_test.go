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

// Sync activity costs the prewarm at most one pass per interval, however often
// an agent writes, and a change is never left out of a later pass.
func TestAnalyticsPrewarmLimitsPassesFromSyncActivity(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := server.NewBroadcaster(0)
		zoneWakes := make(chan struct{})
		var passes atomic.Int32
		var day atomic.Value
		day.Store("monday")
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runAnalyticsPrewarm(ctx, func(context.Context) error {
				passes.Add(1)
				return nil
			}, func() string { return day.Load().(string) }, b, zoneWakes)
		}()
		defer func() { cancel(); <-done }()

		synctest.Wait()
		require.EqualValues(t, 1, passes.Load(), "startup pass")

		// An agent writes every 5 seconds for just under the interval.
		for range 119 {
			b.Emit("sync")
			synctest.Sleep(5 * time.Second)
		}
		require.EqualValues(t, 1, passes.Load(), "no pass before the interval ends")
		synctest.Sleep(5 * time.Second)
		require.EqualValues(t, 2, passes.Load(), "one pass covers every write since startup")

		synctest.Sleep(time.Hour)
		require.EqualValues(t, 2, passes.Load(), "no pass without a change")
		b.Emit("sync")
		synctest.Wait()
		require.EqualValues(t, 3, passes.Load(), "a change after a quiet interval runs at once")

		zoneWakes <- struct{}{}
		synctest.Wait()
		require.EqualValues(t, 4, passes.Load(), "a new timezone does not wait")

		day.Store("tuesday")
		synctest.Sleep(16 * time.Minute)
		require.EqualValues(t, 5, passes.Load(), "a new day does not wait for a change")
	})
}
