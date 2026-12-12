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

// A sync wake from the broadcaster runs another prewarm pass.
func TestAnalyticsPrewarmRunsAgainOnSyncWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := server.NewBroadcaster(100 * time.Millisecond)

		var passes atomic.Int32
		pass := func(context.Context) error {
			passes.Add(1)
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runAnalyticsPrewarm(ctx, pass, func() string { return "" }, b, make(chan struct{}))
		}()
		defer func() { cancel(); <-done }()

		synctest.Wait()
		require.EqualValues(t, 1, passes.Load(), "startup pass")

		b.Emit("sync")
		synctest.Wait()
		require.EqualValues(t, 2, passes.Load(), "pass after sync wake")
	})
}
